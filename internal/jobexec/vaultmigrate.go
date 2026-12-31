package jobexec

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// verbVaultMgmtMigrate copies the bloc's secrets from its inception vault
// into its mgmt vault, checks the copy, moves the deployment repositories
// to the mgmt vault, and records that the bloc's vault has moved.
const verbVaultMgmtMigrate = "vault.mgmt.migrate"

// vaultMigrateBudget is how long vault.mgmt.migrate has to stop once a
// cancel arrives. The copy stops between paths, and genesis gets an
// interrupt and most of the budget.
const vaultMigrateBudget = 90 * time.Second

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbVaultMgmtMigrate, cancelBudget: vaultMigrateBudget, run: runVaultMgmtMigrate})

// The codes vault.mgmt.migrate refuses with. Each belongs to one step, so
// whoever reads a job's code knows which step stopped it. They are part of
// the verb's contract, so none changes once it ships.
const (
	// render.
	codeMigrateConfigMissing = "VAULT_MIGRATE_CONFIG_MISSING"

	// preflight.
	codeMigrateBusy            = "VAULT_MIGRATE_BUSY"
	codeMigrateMgmtDown        = "VAULT_MIGRATE_MGMT_DOWN"
	codeMigrateTargetMissing   = "VAULT_MIGRATE_TARGET_MISSING"
	codeMigrateTargetUntrusted = "VAULT_MIGRATE_TARGET_UNTRUSTED"
	codeMigrateSealed          = "VAULT_MIGRATE_SEALED"
	codeMigrateHoldersNotSet   = "VAULT_MIGRATE_HOLDERS_NOT_SET"
	codeMigrateHoldersUnusable = "VAULT_MIGRATE_HOLDERS_UNUSABLE"
	codeMigratePreflightFailed = "VAULT_MIGRATE_PREFLIGHT_FAILED"

	// copy.
	codeMigrateCopyFailed = "VAULT_MIGRATE_COPY_FAILED"
	codeMigrateConflict   = "VAULT_MIGRATE_CONFLICT"

	// verify.
	codeMigrateVerifyFailed = "VAULT_MIGRATE_VERIFY_FAILED"
	codeMigrateMismatch     = "VAULT_MIGRATE_MISMATCH"

	// update-secrets.
	codeMigrateProviderFailed = "VAULT_MIGRATE_PROVIDER_FAILED"
	codeMigrateRecheckFailed  = "VAULT_MIGRATE_RECHECK_FAILED"

	// gate.
	codeMigrateGateFailed = "VAULT_MIGRATE_GATE_FAILED"
)

// The migration's own steps, by name. It shares render, preflight, and
// gate with the other bloc verbs.
const (
	migrateStepCopy    = "copy"
	migrateStepVerify  = "verify"
	migrateStepSecrets = "update-secrets"
)

// migrateSecretRoot is the mount the migration copies, which holds every
// secret Genesis and ocfp keep for the bloc.
const migrateSecretRoot = "secret"

// migrateNamesMax bounds how many key names a refusal or summary lists.
const migrateNamesMax = 50

// migrateConfigMax bounds the bytes of a repository's .genesis/config the
// migration reads.
const migrateConfigMax = 64 << 10

// migrateLedgerName is the file, in the env's state directory, that lists
// each key an earlier run wrote to the mgmt vault, by path and key name.
const migrateLedgerName = "migrate-copied"

// vaultMigrate is the vault.mgmt.migrate verb, with what it reads from its
// host made explicit.
type vaultMigrate struct {
	blocDeploy

	// seal reads a vault node's seal status, checking its certificate
	// against the vault's CA.
	seal sealReader

	// targets opens the host's safe targets.
	targets migrateTargets

	// recorded reports whether the bloc's vault-migrated marker is
	// recorded, and record records it.
	recorded func(bloc string) (bool, error)
	record   func(bloc string) error

	// firstTarget is the safe target the bloc's vault client tries first.
	firstTarget func(bloc string) (string, error)

	// holders lists the bloc's unseal share holders' public key files,
	// in share order, and the seal threshold the bloc config names, which
	// is zero when it names none.
	holders func(bloc string) ([]string, int, error)
}

// migrateTargets opens the host's safe targets.
type migrateTargets interface {
	// url returns the URL of the target, which must hold a token.
	url(name string) (string, error)

	// open opens the target's vault with its token. With chainCA set, the
	// vault's certificate must chain to it.
	open(name string, chainCA []byte) (vault.KV, error)
}

// migrateRepo is a deployment repository and the safe alias its Genesis
// secrets provider names, which is empty when it names none.
type migrateRepo struct {
	name, dir, alias string
}

// migrateRun is one run of vault.mgmt.migrate.
type migrateRun struct {
	*vaultRun

	m vaultMigrate

	// inception and mgmt are the two safe targets' names, and from and to
	// their vaults. from stays nil once the bloc has migrated.
	inception, mgmt string
	from, to        vault.KV

	// migrated is set when the preflight found the marker recorded.
	migrated bool

	// moved is set when the preflight found a repository on the mgmt
	// vault already, after which no key the mgmt vault holds is
	// overwritten.
	moved bool

	// repos are the deployment repositories the preflight found.
	repos []migrateRepo

	// ledger holds each key an earlier run wrote, as path and key.
	ledger map[[2]string]bool

	// codes are the codes the checks the migration shares with the
	// decommission refuse with.
	codes sharedCodes
}

// sharedCodes are the codes of the checks that vault.mgmt.migrate and
// vault.inception.decommission both make, so each verb's refusals carry its
// own codes.
type sharedCodes struct {
	targetMissing, targetUntrusted, sealed, gate string
}

// migrateCodes are the migration's codes for the shared checks.
func migrateCodes() sharedCodes {
	return sharedCodes{
		targetMissing: codeMigrateTargetMissing, targetUntrusted: codeMigrateTargetUntrusted,
		sealed: codeMigrateSealed, gate: codeMigrateGateFailed,
	}
}

// migrateKind is the migration's part in the shared steps.
func migrateKind() blocKind {
	return blocKind{
		verb: verbVaultMgmtMigrate, state: "vault", render: blocenv.RenderVault,
		configMissing: codeMigrateConfigMissing, busy: codeMigrateBusy, mgmtDown: codeMigrateMgmtDown,
	}
}

// migrate runs the verb's steps in order, and stops at the first one that
// does not succeed. A step's failure that names no code of its own takes
// the step's code, so every failure of the verb names one.
func (v vaultMigrate) migrate(ctx context.Context, j Job) (int, error) {
	x := &migrateRun{vaultRun: &vaultRun{blocRun: newBlocRun(v.blocDeploy, migrateKind(), j), seal: v.seal}, m: v, codes: migrateCodes()}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, coded(codeMigrateConfigMissing, x.render)},
		{blocStepPreflight, coded(codeMigratePreflightFailed, x.preflight)},
		{migrateStepCopy, coded(codeMigrateCopyFailed, x.copy)},
		{migrateStepVerify, coded(codeMigrateVerifyFailed, x.verify)},
		{migrateStepSecrets, coded(codeMigrateProviderFailed, x.updateSecrets)},
		{blocStepGate, coded(codeMigrateGateFailed, x.gate)},
		{migrateStepHandoff, coded(codeMigrateHandoffFailed, x.sealHandoff)},
	})
}

// coded turns a failed step's error that is no refusal into a refusal
// with code. A cancel, or a record that could not be written, passes as
// it is.
func coded(code string, fn func(context.Context) (string, int, error)) func(context.Context) (string, int, error) {
	return func(ctx context.Context) (string, int, error) {
		msg, exit, err := fn(ctx)

		var failure *mgmtStepError
		if errors.As(err, &failure) {
			return "", 0, mgmtenv.Refuse(code, "%s", failure.Error())
		}

		return msg, exit, err
	}
}

// render reads the mgmt vault's env from the bloc config and vault, only to
// learn its name, deployment, and secrets base. It writes nothing.
func (x *migrateRun) render(ctx context.Context) (string, int, error) {
	_, code, err := x.blocRun.render(ctx)
	if err != nil || code != 0 {
		return "", code, err
	}

	x.inception = x.in.Bloc + vault.InceptionTargetSuffix
	x.mgmt = x.in.Bloc + vault.MgmtTargetSuffix

	return fmt.Sprintf("the mgmt vault is %s, env %s in the %s repository, and its safe target is %s",
		x.rendered.Deployment, x.rendered.Env, x.rendered.Repo, x.mgmt), 0, nil
}

// preflight takes the vault env's lock, which vault.mgmt.create takes too,
// refuses while any genesis runs on the host, and checks that both safe
// targets answer, that the mgmt target presents a certificate that chains
// to the vault's CA, and that every node of the vault is unsealed. It reads
// the marker, the repositories, and the ledger. A bloc that has yet to
// migrate also needs its unseal share holders recorded.
func (x *migrateRun) preflight(ctx context.Context) (string, int, error) {
	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.noGenesis(codeMigrateBusy)
	if err != nil {
		return "", 0, err
	}

	x.migrated, err = x.m.recorded(x.in.Bloc)
	if err != nil {
		return "", 0, vaultRefusal(err, stepFailed(err))
	}

	ca, err := vaultCA(x.in.Vault, x.rendered.SecretsBase)
	if err != nil {
		return "", 0, mgmtenv.Refuse(x.codes.targetUntrusted, "%s, so the mgmt target cannot be checked before its token is sent", err.Error())
	}

	x.ca = ca

	err = x.trustMgmt(ctx)
	if err != nil {
		return "", 0, err
	}

	states, err := x.states(ctx, blocStepPreflight, x.codes.sealed)
	if err != nil {
		return "", 0, err
	}

	if n := countStates(states, func(s sealState) bool { return !s.Initialized || s.Sealed }); n > 0 {
		return "", 0, mgmtenv.Refuse(x.codes.sealed, "%d of the %d nodes of %s are sealed or not initialized", n, len(states), x.rendered.Deployment)
	}

	err = x.checkHolders(states[0])
	if err != nil {
		return "", 0, err
	}

	err = x.keepCA(blocStepPreflight)
	if err != nil {
		return "", 0, err
	}

	err = x.openTargets()
	if err != nil {
		return "", 0, err
	}

	x.repos, err = migrateRepos(x.d.genesis.deployments)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	onInception, onMgmt := x.aliasCounts(x.repos)
	x.moved = onMgmt > 0

	x.ledger, err = readLedger(x.ledgerPath())
	if err != nil {
		return "", 0, stepFailed(err)
	}

	marker := "absent"
	if x.migrated {
		marker = "recorded"
	}

	err = x.progress(blocStepPreflight, [][2]string{
		{"nodes", strconv.Itoa(len(states))},
		{"marker", marker},
		{"repos_on_inception", strconv.Itoa(onInception)},
		{"repos_on_mgmt", strconv.Itoa(onMgmt)},
	})
	if err != nil {
		return "", 0, err
	}

	if x.migrated {
		return fmt.Sprintf("the bloc's vault has migrated already, so this run checks the move; all %d nodes of %s are unsealed, and %d repositories name %s",
			len(states), x.rendered.Deployment, onMgmt, x.mgmt), 0, nil
	}

	return fmt.Sprintf("all %d nodes of %s are unsealed, both safe targets answer, and %d repositories name %s and %d name %s",
		len(states), x.rendered.Deployment, onInception, x.inception, onMgmt, x.mgmt), 0, nil
}

// openTargets opens the mgmt target, checked against the vault's CA, and
// then the inception target, which a bloc that has already migrated no
// longer needs.
func (x *migrateRun) openTargets() error {
	var err error

	x.to, err = x.openTarget(x.mgmt, x.ca)
	if err != nil {
		return err
	}

	if x.migrated {
		return nil
	}

	x.from, err = x.openTarget(x.inception, nil)

	return err
}

// checkHolders makes the last step's own checks on the holders before
// anything is copied, since that step runs once the vault has moved. A bloc
// that has already migrated is past that point, and its last step still
// makes the checks itself.
func (x *migrateRun) checkHolders(seal sealState) error {
	if x.migrated {
		return nil
	}

	_, err := x.usableHolders(seal, holderRefusals{
		none:    codeMigrateHoldersNotSet,
		invalid: codeMigrateHoldersUnusable,
		advice: "; this run copied nothing, so record each holder's public key with the " + verbVaultHoldersSet +
			" job, then run the migration again",
	})

	return err
}

// noGenesis refuses with code while any genesis process other than one
// that stands aside runs on the host, whatever env it acts on, since a run
// that writes a secret to the inception vault during the migration would
// leave that secret behind.
func (x *migrateRun) noGenesis(code string) error {
	procs, err := x.d.procs()
	if err != nil {
		return stepFailed(fmt.Errorf("list the host's processes: %w", err))
	}

	for _, p := range procs {
		if p.pid == x.d.self || !runsGenesis(p.args) || x.d.aside != nil && x.d.aside(p.pid) {
			continue
		}

		return mgmtenv.Refuse(code, "genesis is running as process %d, and the bloc's secrets must not change while they move", p.pid)
	}

	return nil
}

// runsGenesis reports whether a process's arguments run genesis.
func runsGenesis(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool { return filepath.Base(a) == "genesis" })
}

// trustMgmt checks that the mgmt target's address presents a certificate
// that chains to the vault's CA, and that the vault there is initialized
// and unsealed, before any request carries the target's token.
func (x *migrateRun) trustMgmt(ctx context.Context) error {
	raw, err := x.m.targets.url(x.mgmt)
	if err != nil {
		return mgmtenv.Refuse(x.codes.targetMissing, "the host's safe has no target %s with a token, which the vault's kit registers after its deploy", x.mgmt)
	}

	addr, err := targetAddr(raw)
	if err != nil {
		return mgmtenv.Refuse(x.codes.targetUntrusted, "the safe target %s has no https address: %s", x.mgmt, err.Error())
	}

	s, err := x.seal(ctx, x.ca, addr)
	if err != nil {
		return mgmtenv.Refuse(x.codes.targetUntrusted, "the safe target %s at %s does not answer with a certificate that chains to the vault's CA", x.mgmt, addr)
	}

	if !s.Initialized || s.Sealed {
		return mgmtenv.Refuse(x.codes.sealed, "the vault at the safe target %s is sealed or not initialized", x.mgmt)
	}

	return nil
}

// targetAddr is the host and port of an https target URL.
func targetAddr(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return "", errors.New("its URL is not https://host[:port]")
	}

	port := u.Port()
	if port == "" {
		port = "443"
	}

	return net.JoinHostPort(u.Hostname(), port), nil
}

// openTarget opens the safe target name, and checks that its token can
// list the secret mount.
func (x *migrateRun) openTarget(name string, chainCA []byte) (vault.KV, error) {
	kv, err := x.m.targets.open(name, chainCA)
	if err != nil {
		return nil, mgmtenv.Refuse(x.codes.targetMissing, "the host's safe target %s cannot be opened", name)
	}

	_, err = kv.List(migrateSecretRoot)
	if err != nil {
		return nil, mgmtenv.Refuse(x.codes.targetMissing, "the vault of the safe target %s does not list %s/ with the target's token", name, migrateSecretRoot)
	}

	return kv, nil
}

// aliasCounts counts the repositories whose provider names the inception
// target and the mgmt target.
func (x *migrateRun) aliasCounts(repos []migrateRepo) (int, int) {
	var onInception, onMgmt int

	for _, r := range repos {
		switch r.alias {
		case x.inception:
			onInception++
		case x.mgmt:
			onMgmt++
		}
	}

	return onInception, onMgmt
}

// copy copies each key of the inception vault's secret mount that the mgmt
// vault lacks, or holds another value for when this job wrote that key
// before and no repository has moved yet. It writes nothing to the
// inception vault. A key the mgmt vault holds another value for, which
// this job did not write, is a conflict, and the step refuses once every
// other key is copied. Once the bloc's vault has migrated, it only carries
// the bloc's Cloudflare secrets, which carryCloudflare describes.
func (x *migrateRun) copy(ctx context.Context) (string, int, error) {
	if x.migrated {
		return x.carryCloudflare(ctx)
	}

	c, err := x.copyKeys(ctx, x.from, migrateSecretRoot, migrateStepCopy, codeMigrateCopyFailed, true)
	if err != nil {
		return "", 0, err
	}

	err = x.progress(migrateStepCopy, [][2]string{
		{"copied", strconv.Itoa(c.written)},
		{"updated", strconv.Itoa(c.updated)},
		{"same", strconv.Itoa(c.same)},
		{"conflicts", strconv.Itoa(len(c.conflicts))},
	})
	if err != nil {
		return "", 0, err
	}

	if len(c.conflicts) > 0 {
		return "", 0, mgmtenv.Refuse(codeMigrateConflict,
			"the mgmt vault holds another value, which this job did not write, for %d keys: %s; nothing was overwritten, and a run goes on only once those keys hold the inception vault's values",
			len(c.conflicts), names(c.conflicts))
	}

	return fmt.Sprintf("copied %d keys and updated %d into the mgmt vault, and left %d that it already held; the vault's own plain unseal shares at %s are not copied",
		c.written, c.updated, c.same, x.sharesPath()), 0, nil
}

// migrateSkipped is how the copy step begins its message once the bloc's
// vault has migrated.
const migrateSkipped = "skipped, since the bloc's vault has migrated and the mgmt vault is the source of truth"

// cloudflarePath is the path of the bloc's Cloudflare secrets, where an
// operator writes the bloc's Cloudflare API token.
func (x *migrateRun) cloudflarePath() string {
	return migrateSecretRoot + "/" + x.in.Bloc + "/cloudflare"
}

// carryCloudflare copies each key under the bloc's Cloudflare path that the
// inception vault holds and the mgmt vault lacks, once the bloc's vault has
// migrated. An operator who follows an older runbook writes the token to
// the inception vault after the move, where ingress.reconcile no longer
// reads it. The mgmt vault's value wins wherever both hold a key, and an
// inception vault that cannot be opened or listed, such as one that was
// decommissioned, leaves nothing to carry. It logs each key by path and
// key name, and never a value.
func (x *migrateRun) carryCloudflare(ctx context.Context) (string, int, error) {
	p := x.cloudflarePath()

	from, ok := x.inceptionIfOpen()
	if !ok {
		return migrateSkipped + "; the inception vault cannot be opened, so nothing under " + p + " was carried", 0, nil
	}

	c, err := x.copyKeys(ctx, from, p, migrateStepCopy, codeMigrateCopyFailed, false)
	if err != nil {
		return "", 0, err
	}

	for _, k := range c.conflicts {
		err = x.j.Log("stdout", "kept the mgmt vault's "+k)
		if err != nil {
			return "", 0, err
		}
	}

	if c.written == 0 {
		return fmt.Sprintf("%s; the inception vault holds no key under %s that the mgmt vault lacks", migrateSkipped, p), 0, nil
	}

	keys := "keys"
	if c.written == 1 {
		keys = "key"
	}

	return fmt.Sprintf("carried %d %s under %s that the inception vault gained after the move, and kept the mgmt vault's value of %d", c.written, keys, p, len(c.conflicts)), 0, nil
}

// inceptionIfOpen opens the inception vault and lists its secret mount,
// and reports false when either fails, as for a vault that was
// decommissioned.
func (x *migrateRun) inceptionIfOpen() (vault.KV, bool) {
	from, err := x.m.targets.open(x.inception, nil)
	if err != nil {
		return nil, false
	}

	_, err = from.List(migrateSecretRoot)

	return from, err == nil
}

// copyCounts is what a copy did, by key.
type copyCounts struct {
	written, updated, same int
	conflicts              []string
}

// copyKeys walks base in from, the inception vault, and copies each key
// through vault.CopyKey, but for the mgmt vault's own plain unseal shares.
// With mayUpdate set, it overwrites a differing key that the ledger holds
// while no repository has moved. It logs each key it writes by path and key
// name, and records it in the ledger. A key it cannot copy is a refusal
// with code.
func (x *migrateRun) copyKeys(ctx context.Context, from vault.KV, base, step, code string, mayUpdate bool) (copyCounts, error) {
	var c copyCounts

	from = vault.WithoutPlainShares(from, x.rendered.SecretsBase)

	ledger, err := openLedger(x.ledgerPath())
	if err != nil {
		return c, stepFailed(err)
	}

	defer func() { _ = ledger.Close() }()

	err = vault.WalkKeys(ctx, from, base, func(path string, data map[string]any) error {
		err := x.j.Checkpoint()
		if err != nil {
			return err
		}

		for _, key := range sortedKeys(data) {
			overwrite := mayUpdate && !x.moved && x.ledger[[2]string{path, key}]

			outcome, err := vault.CopyKey(from, x.to, path, key, overwrite)
			if err != nil {
				return mgmtenv.Refuse(code, "copying %s:%s failed: %s", path, key, quote(err.Error()))
			}

			switch outcome {
			case vault.CopySame:
				c.same++

				continue
			case vault.CopyConflict:
				c.conflicts = append(c.conflicts, path+":"+key)

				continue
			case vault.CopyWritten:
				c.written++
			case vault.CopyUpdated:
				c.updated++
			}

			err = x.wrote(ledger, step, path, key, outcome)
			if err != nil {
				return err
			}
		}

		return nil
	})

	return c, x.walkErr(err, code)
}

// wrote logs a key the copy wrote and adds it to the ledger.
func (x *migrateRun) wrote(ledger *os.File, step, path, key string, outcome vault.CopyOutcome) error {
	did := "copied"
	if outcome == vault.CopyUpdated {
		did = "updated"
	}

	if !strings.ContainsAny(path+key, "\t\n") {
		_, err := ledger.WriteString(path + "\t" + key + "\n")
		if err != nil {
			return stepFailed(fmt.Errorf("record %s:%s in the ledger: %w", path, key, err))
		}

		x.ledger[[2]string{path, key}] = true
	}

	_ = step

	return x.j.Log("stdout", did+" "+path+":"+key)
}

// walkErr passes a refusal, a cancel, or a record that could not be written
// as it is, and makes any other error of a walk a refusal with code. An
// error of a walk names paths, and never a value.
func (x *migrateRun) walkErr(err error, code string) error {
	if err == nil {
		return nil
	}

	var refusal *mgmtenv.Refusal
	if errors.As(err, &refusal) || errors.Is(err, ErrCanceled) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}

	var failure *mgmtStepError
	if errors.As(err, &failure) {
		return err
	}

	return mgmtenv.Refuse(code, "the inception vault could not be walked: %s", quote(err.Error()))
}

// verify checks that every key of the inception vault's secret mount is in
// the mgmt vault with the same value, but for the vault's own plain unseal
// shares. It compares HMAC-SHA-256 digests under a key made for the run, in
// constant time, and never shows a value or a digest.
func (x *migrateRun) verify(ctx context.Context) (string, int, error) {
	if x.migrated {
		return "skipped, since the bloc's vault has migrated and the inception vault may be out of date", 0, nil
	}

	r, err := x.compare(ctx, codeMigrateVerifyFailed)
	if err != nil {
		return "", 0, err
	}

	err = x.progress(migrateStepVerify, [][2]string{
		{"matched", strconv.Itoa(r.Matched)},
		{"missing", strconv.Itoa(len(r.Missing))},
		{"differing", strconv.Itoa(len(r.Differing))},
	})
	if err != nil {
		return "", 0, err
	}

	if refusal := r.refusal(codeMigrateMismatch); refusal != nil {
		return "", 0, refusal
	}

	return fmt.Sprintf("all %d keys of the inception vault, leaving out the vault's own plain unseal shares, are in the mgmt vault with the same values", r.Matched), 0, nil
}

// comparison is what a compare of the two vaults found.
type comparison struct{ vault.Comparison }

// refusal is the refusal with code for keys missing or differing, or nil.
func (r comparison) refusal(code string) error {
	if r.Clean() {
		return nil
	}

	return mgmtenv.Refuse(code, "of the inception vault's keys, %d match, %d are missing from the mgmt vault (%s), and %d differ (%s)",
		r.Matched, len(r.Missing), names(r.Missing), len(r.Differing), names(r.Differing))
}

// compare compares each key of the inception vault's secret mount with the
// mgmt vault's, through vault.CompareTrees, which compares keyed digests
// under a key made for the run and never shows a value or a digest. An
// inception vault that holds no key is a refusal, since 0 of 0 keys that
// match prove nothing about the mgmt vault. It passes over the mgmt vault's
// own plain unseal shares, which copyKeys leaves out.
func (x *migrateRun) compare(ctx context.Context, code string) (comparison, error) {
	from := vault.WithoutPlainShares(x.from, x.rendered.SecretsBase)

	r, err := vault.CompareTrees(ctx, from, x.to, migrateSecretRoot, x.j.Checkpoint)

	var unread *vault.DestinationReadError
	if errors.As(err, &unread) {
		return comparison{r}, mgmtenv.Refuse(code, "the mgmt vault does not read %s: %s", unread.Path, quote(unread.Err.Error()))
	}

	err = x.walkErr(err, code)
	if err == nil && r.Matched+len(r.Missing)+len(r.Differing) == 0 {
		err = mgmtenv.Refuse(code, "the inception vault shows no key under %s/ through the safe target %s, which proves nothing about the mgmt vault; check that the target reaches the bloc's own inception vault and that its token may list %s/, then retry",
			migrateSecretRoot, x.inception, migrateSecretRoot)
	}

	return comparison{r}, err
}

// updateSecrets moves each repository whose Genesis secrets provider names
// the inception target to the mgmt target, through `genesis
// secrets-provider`, and commits the repository's .genesis/config when it
// is a git checkout. It then copies any key that went missing in the
// meantime, verifies again, and records the bloc's vault-migrated marker,
// after which ocfp reads the bloc's vault from the mgmt target first.
func (x *migrateRun) updateSecrets(ctx context.Context) (string, int, error) {
	err := x.noGenesis(codeMigrateProviderFailed)
	if err != nil {
		return "", 0, err
	}

	moved := 0

	for _, r := range x.repos {
		switch r.alias {
		case x.inception:
			err = x.moveRepo(ctx, r)
			if err != nil {
				return "", 0, err
			}

			moved++
		case x.mgmt:
		default:
			err = x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: migrateStepSecrets, Message: fmt.Sprintf(
				"the %s repository's secrets provider names %s, neither of the bloc's targets, so this run leaves it alone", r.name, aliasName(r.alias))})
			if err != nil {
				return "", 0, err
			}
		}
	}

	if x.migrated {
		return fmt.Sprintf("moved %d repositories to %s; the marker was recorded already", moved, x.mgmt), 0, nil
	}

	// No repository writes to the inception vault any more, so a key that
	// is still missing is copied now, and the vaults are compared again.
	x.moved = true

	c, err := x.copyKeys(ctx, x.from, migrateSecretRoot, migrateStepSecrets, codeMigrateRecheckFailed, false)
	if err != nil {
		return "", 0, err
	}

	r, err := x.compare(ctx, codeMigrateRecheckFailed)
	if err != nil {
		return "", 0, err
	}

	if refusal := r.refusal(codeMigrateRecheckFailed); refusal != nil {
		return "", 0, refusal
	}

	err = x.m.record(x.in.Bloc)
	if err != nil {
		return "", 0, mgmtenv.Refuse(codeMigrateProviderFailed, "the bloc's vault-migrated marker could not be recorded: %s", quote(err.Error()))
	}

	return fmt.Sprintf("moved %d repositories to %s, copied %d keys that went missing meanwhile, matched all %d keys again, and recorded the bloc's vault-migrated marker",
		moved, x.mgmt, c.written, r.Matched), 0, nil
}

// moveRepo has genesis point the repository's secrets provider at the mgmt
// target, checks that it does, and commits .genesis/config when the
// repository is a git checkout. Nothing is ever pushed.
func (x *migrateRun) moveRepo(ctx context.Context, r migrateRepo) error {
	code, err := x.secretsProvider(ctx, r.dir)
	if err != nil {
		return err
	}

	if code != 0 {
		return mgmtenv.Refuse(codeMigrateProviderFailed, "genesis secrets-provider %s exited %d in the %s repository", x.mgmt, code, r.name)
	}

	alias, err := repoAlias(r.dir)
	if err != nil || alias != x.mgmt {
		return mgmtenv.Refuse(codeMigrateProviderFailed, "the %s repository's secrets provider does not name %s after genesis secrets-provider", r.name, x.mgmt)
	}

	err = x.j.Log("stdout", "moved the "+r.name+" repository's secrets provider to "+x.mgmt)
	if err != nil {
		return err
	}

	git, err := fileExists(filepath.Join(r.dir, ".git"))
	if err != nil || !git || x.d.commit == nil {
		return nil //nolint:nilerr // a repository that cannot be read as a checkout is not one
	}

	err = x.d.commit(ctx, r.dir, filepath.Join(".genesis", "config"))
	if err != nil {
		return x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: migrateStepSecrets, Message: fmt.Sprintf(
			"the %s repository's secrets provider moved but was not committed: %s", r.name, quote(err.Error()))})
	}

	return nil
}

// secretsProvider runs `genesis secrets-provider <mgmt target>` in dir,
// with its output going to the job's log. The command names the target's
// URL and settings, and never its token.
func (x *migrateRun) secretsProvider(ctx context.Context, dir string) (int, error) {
	r := x.d.genesis
	r.step, r.args, r.stdout, r.stderr = migrateStepSecrets, []string{x.mgmt}, nil, nil

	path, err := r.lookPath("genesis")
	if err != nil {
		return 1, x.j.Log("stderr", "genesis is not on this host's PATH: "+quote(err.Error()))
	}

	err = x.j.Checkpoint()
	if err != nil {
		return 0, err
	}

	return r.runGenesis(ctx, x.j, path, genesisTarget{name: "secrets-provider", dir: dir})
}

// gate checks that every node of the vault is initialized and unsealed,
// that the marker is recorded, that no repository names the inception
// target, and that the bloc's vault client now goes to the mgmt target,
// whose vault holds the bloc's config.
func (x *migrateRun) gate(ctx context.Context) (string, int, error) {
	states, err := x.states(ctx, blocStepGate, x.codes.gate)
	if err != nil {
		return "", 0, err
	}

	sealed := countStates(states, func(s sealState) bool { return !s.Initialized || s.Sealed })

	repos, err := migrateRepos(x.d.genesis.deployments)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	var left []string

	for _, r := range repos {
		if r.alias == x.inception {
			left = append(left, r.name)
		}
	}

	recorded, err := x.m.recorded(x.in.Bloc)
	if err != nil {
		return "", 0, vaultRefusal(err, stepFailed(err))
	}

	first, err := x.m.firstTarget(x.in.Bloc)
	if err != nil {
		return "", 0, vaultRefusal(err, stepFailed(err))
	}

	marker := "absent"
	if recorded {
		marker = "recorded"
	}

	err = x.progress(blocStepGate, [][2]string{
		{"nodes", strconv.Itoa(len(states))},
		{"sealed", strconv.Itoa(sealed)},
		{"marker", marker},
		{"repos_on_inception", strconv.Itoa(len(left))},
	})
	if err != nil {
		return "", 0, err
	}

	switch {
	case sealed > 0:
		return "", 0, mgmtenv.Refuse(x.codes.gate, "%d of the %d nodes of %s are sealed or not initialized", sealed, len(states), x.rendered.Deployment)
	case !recorded:
		return "", 0, mgmtenv.Refuse(x.codes.gate, "the bloc's vault-migrated marker is not recorded")
	case len(left) > 0:
		return "", 0, mgmtenv.Refuse(x.codes.gate, "%d repositories still name %s: %s", len(left), x.inception, names(left))
	case first != x.mgmt:
		return "", 0, mgmtenv.Refuse(x.codes.gate, "the bloc's vault client does not go to %s first", x.mgmt)
	}

	config := migrateSecretRoot + "/config/" + x.in.Bloc

	held, err := x.to.List(config)
	if err != nil || len(held) == 0 {
		return "", 0, mgmtenv.Refuse(x.codes.gate, "the mgmt vault does not list the bloc's config at %s", config)
	}

	return fmt.Sprintf("all %d nodes of %s are unsealed, the marker is recorded, no repository names %s, and the bloc's config reads from %s",
		len(states), x.rendered.Deployment, x.inception, x.mgmt), 0, nil
}

// ledgerPath is the ledger's file in the env's state directory.
func (x *migrateRun) ledgerPath() string { return filepath.Join(x.state, migrateLedgerName) }

// readLedger reads the keys the ledger at path lists. A ledger that does
// not exist lists none.
func readLedger(path string) (map[[2]string]bool, error) {
	out := map[[2]string]bool{}

	f, err := os.Open(path) //nolint:gosec // the env's own ledger under ocfp's state home
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}

	if err != nil {
		return nil, fmt.Errorf("read the migration's ledger: %w", err)
	}

	defer func() { _ = f.Close() }()

	s := bufio.NewScanner(f)
	for s.Scan() {
		path, key, ok := strings.Cut(s.Text(), "\t")
		if ok {
			out[[2]string{path, key}] = true
		}
	}

	err = s.Err()
	if err != nil {
		return nil, fmt.Errorf("read the migration's ledger: %w", err)
	}

	return out, nil
}

// openLedger opens the ledger at path to add to it.
func openLedger(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // the env's own ledger under ocfp's state home
	if err != nil {
		return nil, fmt.Errorf("open the migration's ledger: %w", err)
	}

	return f, nil
}

// migrateRepos lists the Genesis deployment repositories under dir, which
// each hold a .genesis/config, with the safe alias their secrets provider
// names.
func migrateRepos(dir string) ([]migrateRepo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read the deployments directory: %w", err)
	}

	var repos []migrateRepo

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		repo := filepath.Join(dir, e.Name())

		held, err := fileExists(filepath.Join(repo, ".genesis", "config"))
		if err != nil || !held {
			continue
		}

		alias, err := repoAlias(repo)
		if err != nil {
			return nil, fmt.Errorf("read the %s repository's .genesis/config: %w", e.Name(), err)
		}

		repos = append(repos, migrateRepo{name: e.Name(), dir: repo, alias: alias})
	}

	return repos, nil
}

// repoAlias is the safe alias the secrets provider in the repository's
// .genesis/config names, or "" when it names none.
func repoAlias(repo string) (string, error) {
	alias, _, err := repoProvider(repo)

	return alias, err
}

// repoProvider is the safe alias and the address that the secrets provider
// in the repository's .genesis/config names, each "" when it names none.
func repoProvider(repo string) (string, string, error) {
	data, err := enroll.ReadNoFollow(filepath.Join(repo, ".genesis"), "config", migrateConfigMax)
	if err != nil {
		return "", "", err //nolint:wrapcheck // the caller names the repository
	}

	var cfg struct {
		SecretsProvider struct {
			Alias string `yaml:"alias"`
			URL   string `yaml:"url"`
		} `yaml:"secrets_provider"`
	}

	err = yaml.Unmarshal(data, &cfg)
	if err != nil {
		return "", "", fmt.Errorf("parse it: %w", err)
	}

	return cfg.SecretsProvider.Alias, cfg.SecretsProvider.URL, nil
}

// aliasName names an alias for a message.
func aliasName(alias string) string {
	if alias == "" {
		return "no safe target"
	}

	return quote(alias)
}

// names lists up to migrateNamesMax names, and how many more there are.
func names(all []string) string { return vault.NameList(all, migrateNamesMax) }

// sortedKeys is the keys of data in order.
func sortedKeys(data map[string]any) []string {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	return keys
}

// runVaultMgmtMigrate migrates the bloc's secrets from the host it runs
// on. It takes no arguments: the bloc comes from the host's enrollment.
func runVaultMgmtMigrate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostVaultMigrate().migrate(ctx, j)
}

// hostVaultMigrate is the verb against the host it runs on.
func hostVaultMigrate() vaultMigrate {
	return vaultMigrate{
		blocDeploy: hostBlocDeploy(vaultMigrateBudget, func(bloc string) (blocenv.Inputs, error) {
			return hostBlocInputs(bloc, "", "", "", codeMigrateConfigMissing)
		}),
		seal:        hostSealStatus,
		targets:     hostTargets{},
		recorded:    vault.ReadBlocVaultMigrated,
		record:      vault.RecordBlocVaultMigrated,
		firstTarget: hostFirstTarget,
		holders:     hostSealHolders,
	}
}

// hostFirstTarget is the safe target the vault client of bloc tries first.
func hostFirstTarget(bloc string) (string, error) {
	names, err := vault.BlocSafeTargetNames(bloc)
	if err != nil {
		return "", fmt.Errorf("order the safe targets of %s: %w", bloc, err)
	}

	if len(names) == 0 {
		return "", vault.ErrNoBlocForVaultTarget
	}

	return names[0], nil
}

// hostTargets opens the safe targets of the host's ~/.saferc.
type hostTargets struct{}

func (hostTargets) url(name string) (string, error) { return vault.SafeTargetURL(name) } //nolint:wrapcheck // refusals name the target

func (hostTargets) open(name string, chainCA []byte) (vault.KV, error) {
	c, err := vault.NewClientForSafeTarget(name, chainCA)
	if err != nil {
		return nil, err //nolint:wrapcheck // refusals name the target
	}

	return vault.NewSafe(c), nil
}
