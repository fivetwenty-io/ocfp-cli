package jobexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultboot"
)

// verbVaultInceptionDecommission stops the bloc's inception vault once its
// secrets have moved to the mgmt vault and its unseal shares have gone to
// their named holders. It keeps the inception vault's data, root token, and
// safe targets, so the vault can be started again from the same data, and it
// disables the vault's boot unit, so a reboot does not start it.
const verbVaultInceptionDecommission = "vault.inception.decommission"

// vaultDecommissionBudget is how long vault.inception.decommission has to
// stop once a cancel arrives.
const vaultDecommissionBudget = vaultMigrateBudget

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{
	name: verbVaultInceptionDecommission, cancelBudget: vaultDecommissionBudget, run: runVaultInceptionDecommission,
})

// The codes vault.inception.decommission refuses with. Each belongs to one
// step. They are part of the verb's contract, so none changes once it
// ships.
const (
	// render.
	codeDecommissionConfigMissing = "VAULT_DECOMMISSION_CONFIG_MISSING"

	// preflight.
	codeDecommissionBusy            = "VAULT_DECOMMISSION_BUSY"
	codeDecommissionMgmtDown        = "VAULT_DECOMMISSION_MGMT_DOWN"
	codeDecommissionTargetMissing   = "VAULT_DECOMMISSION_TARGET_MISSING"
	codeDecommissionTargetUntrusted = "VAULT_DECOMMISSION_TARGET_UNTRUSTED"
	codeDecommissionSealed          = "VAULT_DECOMMISSION_SEALED"
	codeSealSharesNotHandedOff      = "SEAL_SHARES_NOT_HANDED_OFF"
	codeDecommissionInceptionDown   = "VAULT_DECOMMISSION_INCEPTION_DOWN"
	codeDecommissionPreflightFailed = "VAULT_DECOMMISSION_PREFLIGHT_FAILED"

	// verify.
	codeDecommissionVerifyFailed = "VAULT_DECOMMISSION_VERIFY_FAILED"
	codeDecommissionMismatch     = "VAULT_DECOMMISSION_MISMATCH"

	// gate.
	codeDecommissionGateFailed = "VAULT_DECOMMISSION_GATE_FAILED"

	// stop.
	codeDecommissionStopFailed = "VAULT_DECOMMISSION_STOP_FAILED"
)

// decommissionStepStop is the step that stops the inception vault.
const decommissionStepStop = "stop"

// decommissionRecordName is the file, in the env's state directory, that
// records that the inception vault was stopped. Bastion init reads it there
// and leaves the vault down.
const decommissionRecordName = vaultboot.RetireRecordName

// decommissionRecordMax bounds the bytes of the handoff marker and the
// decommission record the verb reads.
const decommissionRecordMax = 64 << 10

// inceptionDecommission is the vault.inception.decommission verb, with what
// it reads from its host made explicit. It reads through the same parts as
// the migration.
type inceptionDecommission struct {
	vaultMigrate

	// stop stops the bloc's inception vault on the host, keeping its data.
	stop func(ctx context.Context, bloc string) error

	// disableBoot disables the unit that starts the bloc's inception vault
	// when the host boots, and reports whether it was enabled.
	disableBoot func(ctx context.Context, bloc string) (bool, error)
}

// decommissionRecord is what the decommission record holds.
type decommissionRecord struct {
	StoppedAt string `json:"stopped_at"`
	Matched   int    `json:"matched"`
	Differing int    `json:"differing"`
}

// decommissionRun is one run of vault.inception.decommission.
type decommissionRun struct {
	*migrateRun

	stop        func(ctx context.Context, bloc string) error
	disableBoot func(ctx context.Context, bloc string) (bool, error)

	// inceptionAddr is where the inception vault listens, and record the
	// decommission record a run before this one wrote, or nil.
	inceptionAddr string
	record        *decommissionRecord

	// stopped is set when the inception vault no longer answers and a run
	// before this one recorded that it stopped it.
	stopped bool

	// verified is what this run's verify found.
	verified vault.Comparison
}

// decommissionKind is the decommission's part in the shared steps. It
// shares the vault env's state directory and lock with vault.mgmt.create
// and vault.mgmt.migrate.
func decommissionKind() blocKind {
	return blocKind{
		verb: verbVaultInceptionDecommission, state: "vault", render: blocenv.RenderVault,
		configMissing: codeDecommissionConfigMissing, busy: codeDecommissionBusy, mgmtDown: codeDecommissionMgmtDown,
	}
}

// decommissionCodes are the decommission's codes for the checks it shares
// with the migration.
func decommissionCodes() sharedCodes {
	return sharedCodes{
		targetMissing: codeDecommissionTargetMissing, targetUntrusted: codeDecommissionTargetUntrusted,
		sealed: codeDecommissionSealed, gate: codeDecommissionGateFailed,
	}
}

// decommission runs the verb's steps in order, and stops at the first one
// that does not succeed. The inception vault is stopped only after the
// handoff, a fresh verify, and the gate have all passed.
func (v inceptionDecommission) decommission(ctx context.Context, j Job) (int, error) {
	m := &migrateRun{
		vaultRun: &vaultRun{blocRun: newBlocRun(v.blocDeploy, decommissionKind(), j), seal: v.seal},
		m:        v.vaultMigrate, codes: decommissionCodes(),
	}
	x := &decommissionRun{migrateRun: m, stop: v.stop, disableBoot: v.disableBoot}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, coded(codeDecommissionConfigMissing, x.render)},
		{blocStepPreflight, coded(codeDecommissionPreflightFailed, x.preflight)},
		{migrateStepVerify, coded(codeDecommissionVerifyFailed, x.verify)},
		{blocStepGate, coded(codeDecommissionGateFailed, x.gate)},
		{decommissionStepStop, coded(codeDecommissionStopFailed, x.stopInception)},
	})
}

// preflight takes the vault env's lock, refuses while any genesis runs on
// the host, and refuses until the unseal shares' handoff is recorded and
// the mgmt vault holds every sealed share the record names. It then checks
// the mgmt target and the vault's nodes as the migration does, and finds
// whether the inception vault still answers.
func (x *decommissionRun) preflight(ctx context.Context) (string, int, error) {
	err := x.claim(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.noGenesis(codeDecommissionBusy)
	if err != nil {
		return "", 0, err
	}

	handoff, err := x.handoffRecorded()
	if err != nil {
		return "", 0, err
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

	x.to, err = x.openTarget(x.mgmt, ca)
	if err != nil {
		return "", 0, err
	}

	err = x.sealedSharesHeld(handoff)
	if err != nil {
		return "", 0, err
	}

	err = x.findInception(ctx)
	if err != nil {
		return "", 0, err
	}

	inception := "running"
	if x.stopped {
		inception = "stopped"
	}

	err = x.progress(blocStepPreflight, [][2]string{
		{"nodes", strconv.Itoa(len(states))},
		{"handoff", "recorded"},
		{"sealed_shares", strconv.Itoa(handoff.Shares)},
		{"inception", inception},
	})
	if err != nil {
		return "", 0, err
	}

	if x.stopped {
		return fmt.Sprintf("the inception vault was stopped at %s and still does not answer, and the %d sealed shares are in the mgmt vault",
			x.record.StoppedAt, handoff.Shares), 0, nil
	}

	return fmt.Sprintf("the %d unseal shares were handed off at %s, all %d nodes of %s are unsealed, and the inception vault answers at %s",
		handoff.Shares, handoff.HandedOffAt, len(states), x.rendered.Deployment, x.inceptionAddr), 0, nil
}

// handoffRecorded reads the handoff marker that the migration's
// seal-handoff step records, and refuses with SEAL_SHARES_NOT_HANDED_OFF
// while there is none, or while it names no share or another path.
func (x *decommissionRun) handoffRecorded() (handoffMarker, error) {
	var m handoffMarker

	data, err := enroll.ReadNoFollow(x.state, migrateHandoffMarkerName, decommissionRecordMax)
	if errors.Is(err, os.ErrNotExist) {
		return m, mgmtenv.Refuse(codeSealSharesNotHandedOff,
			"no handoff of the unseal shares to their named holders is recorded, so the inception vault, which holds the only other copy, stays up; run %s, whose seal-handoff step records it",
			verbVaultMgmtMigrate)
	}

	if err != nil {
		return m, stepFailed(fmt.Errorf("read the handoff marker: %w", err))
	}

	err = json.Unmarshal(data, &m)
	if err != nil || m.Shares < 1 || m.Path != x.handoffPath() {
		return m, mgmtenv.Refuse(codeSealSharesNotHandedOff, "the handoff marker does not name the sealed shares at %s", x.handoffPath())
	}

	return m, nil
}

// sealedSharesHeld refuses with SEAL_SHARES_NOT_HANDED_OFF unless the mgmt
// vault holds each sealed share the handoff marker names. It reads the
// sealed shares and names none of them.
func (x *decommissionRun) sealedSharesHeld(m handoffMarker) error {
	held, err := x.to.GetAll(m.Path)
	if err != nil && !errors.Is(err, vault.ErrSecretNotFound) {
		return mgmtenv.Refuse(codeSealSharesNotHandedOff, "the mgmt vault does not read %s", m.Path)
	}

	for i := 1; i <= m.Shares; i++ {
		n := strconv.Itoa(i)

		if s, _ := held["share"+n].(string); s == "" {
			return mgmtenv.Refuse(codeSealSharesNotHandedOff, "the handoff marker names %d sealed shares, and the mgmt vault lacks share%s at %s", m.Shares, n, m.Path)
		}
	}

	return nil
}

// findInception finds where the inception vault listens, from its safe
// target, and whether it answers there. One that answers is opened for the
// verify. One that does not is fine only when a run before this one
// recorded that it stopped it.
func (x *decommissionRun) findInception(ctx context.Context) error {
	raw, err := x.m.targets.url(x.inception)
	if err != nil {
		return mgmtenv.Refuse(x.codes.targetMissing, "the host's safe has no target %s with a token, so the inception vault cannot be checked", x.inception)
	}

	x.inceptionAddr, err = listenAddr(raw)
	if err != nil {
		return mgmtenv.Refuse(x.codes.targetMissing, "the safe target %s has no address: %s", x.inception, err.Error())
	}

	x.record, err = readDecommissionRecord(x.recordPath())
	if err != nil {
		return stepFailed(err)
	}

	if !x.d.probe(ctx, x.inceptionAddr) {
		if x.record == nil {
			return mgmtenv.Refuse(codeDecommissionInceptionDown,
				"the inception vault does not answer at %s, and no run of %s stopped it, so the move cannot be verified before it is retired; start it again and rerun",
				x.inceptionAddr, verbVaultInceptionDecommission)
		}

		x.stopped = true

		return nil
	}

	x.from, err = x.openTarget(x.inception, nil)

	return err
}

// listenAddr is the host and port of an http or https target URL.
func listenAddr(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("its URL is not http[s]://host[:port]")
	}

	port := u.Port()

	switch {
	case port != "":
	case u.Scheme == "https":
		port = "443"
	case u.Scheme == "http":
		port = "80"
	default:
		return "", errors.New("its URL is not http[s]://host[:port]")
	}

	return net.JoinHostPort(u.Hostname(), port), nil
}

// verify checks that every key of the inception vault's secret mount is in
// the mgmt vault, as a fresh check before the inception vault stops. A key
// the mgmt vault lacks refuses, since stopping the inception vault would
// leave it unread. A key the mgmt vault holds another value for is counted
// and not refused, because once the bloc has migrated the mgmt vault is the
// source of truth and a rotation there changes values. The compare uses
// keyed digests and never shows a value or a digest.
func (x *decommissionRun) verify(ctx context.Context) (string, int, error) {
	if x.stopped {
		return fmt.Sprintf("skipped, since the inception vault was stopped at %s after %d keys were verified", x.record.StoppedAt, x.record.Matched), 0, nil
	}

	r, err := x.compare(ctx, codeDecommissionVerifyFailed)
	if err != nil {
		return "", 0, err
	}

	x.verified = r.Comparison

	err = x.progress(migrateStepVerify, [][2]string{
		{"matched", strconv.Itoa(r.Matched)},
		{"missing", strconv.Itoa(len(r.Missing))},
		{"differing", strconv.Itoa(len(r.Differing))},
	})
	if err != nil {
		return "", 0, err
	}

	if len(r.Missing) > 0 {
		return "", 0, mgmtenv.Refuse(codeDecommissionMismatch, "%d keys of the inception vault are missing from the mgmt vault (%s), so the inception vault stays up",
			len(r.Missing), names(r.Missing))
	}

	if len(r.Differing) > 0 {
		return fmt.Sprintf("all %d keys of the inception vault are in the mgmt vault, %d with the same values and %d with values changed since the move (%s)",
			r.Matched+len(r.Differing), r.Matched, len(r.Differing), names(r.Differing)), 0, nil
	}

	return fmt.Sprintf("all %d keys of the inception vault are in the mgmt vault with the same values", r.Matched), 0, nil
}

// stopInception stops the inception vault, checks that it no longer
// answers, records that it stopped it, and disables its boot unit. It keeps
// the vault's data, root token, and safe targets.
//
// The record comes before the boot unit, because a rerun refuses a vault
// that is down with no record. A disable that fails therefore fails the
// step, and a rerun finds the record and disables the unit then. The same
// rerun fixes a vault that was retired with its unit left enabled.
func (x *decommissionRun) stopInception(ctx context.Context) (string, int, error) {
	err := x.j.Checkpoint()
	if err != nil {
		return "", 0, err
	}

	if x.stopped {
		boot, err := x.keepDown(ctx)
		if err != nil {
			return "", 0, err
		}

		return fmt.Sprintf("the inception vault was stopped at %s, so nothing is stopped again; %s", x.record.StoppedAt, boot), 0, nil
	}

	err = x.stop(ctx, x.in.Bloc)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("stop the inception vault: %w", err))
	}

	if x.d.probe(ctx, x.inceptionAddr) {
		return "", 0, mgmtenv.Refuse(codeDecommissionStopFailed, "the inception vault still answers at %s after it was stopped", x.inceptionAddr)
	}

	rec := decommissionRecord{
		StoppedAt: time.Now().UTC().Format(time.RFC3339),
		Matched:   x.verified.Matched, Differing: len(x.verified.Differing),
	}

	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("encode the decommission record: %w", err))
	}

	err = writeWhole(x.recordPath(), append(data, '\n'))
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("record the decommission: %w", err))
	}

	boot, err := x.keepDown(ctx)
	if err != nil {
		return "", 0, err
	}

	err = x.progress(decommissionStepStop, [][2]string{
		{"inception", "stopped"},
		{"data", "kept"},
		{"targets", "kept"},
	})
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("the inception vault no longer answers at %s; its data, root token, and safe target %s are kept; %s",
		x.inceptionAddr, x.inception, boot), 0, nil
}

// keepDown disables the stopped inception vault's boot unit, so a reboot
// does not start the vault again, and says what it found.
func (x *decommissionRun) keepDown(ctx context.Context) (string, error) {
	was, err := x.disableBoot(ctx, x.in.Bloc)
	if err != nil {
		return "", mgmtenv.Refuse(codeDecommissionStopFailed,
			"the inception vault is stopped and its data is kept, but a reboot may start it again: %s; fix that and rerun %s",
			err.Error(), verbVaultInceptionDecommission)
	}

	if !was {
		return "its boot unit was not enabled, so a reboot does not start it", nil
	}

	return "its boot unit is now disabled, so a reboot does not start it", nil
}

// recordPath is the decommission record's file.
func (x *decommissionRun) recordPath() string { return filepath.Join(x.state, decommissionRecordName) }

// readDecommissionRecord reads the record at path, and is nil when there is
// none.
func readDecommissionRecord(path string) (*decommissionRecord, error) {
	data, err := enroll.ReadNoFollow(filepath.Dir(path), filepath.Base(path), decommissionRecordMax)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil //nolint:nilnil // no record is not an error
	}

	if err != nil {
		return nil, fmt.Errorf("read the decommission record: %w", err)
	}

	var r decommissionRecord

	err = json.Unmarshal(data, &r)
	if err != nil {
		return nil, fmt.Errorf("parse the decommission record: %w", err)
	}

	return &r, nil
}

// runVaultInceptionDecommission retires the bloc's inception vault on the
// host it runs on. It takes no arguments: the bloc comes from the host's
// enrollment.
func runVaultInceptionDecommission(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostInceptionDecommission().decommission(ctx, j)
}

// hostInceptionDecommission is the verb against the host it runs on.
func hostInceptionDecommission() inceptionDecommission {
	// The migration's host parts serve, and its budget is this verb's too,
	// so only the code a missing bloc config refuses with changes.
	m := hostVaultMigrate()
	m.inputs = func(bloc string) (blocenv.Inputs, error) {
		return hostBlocInputs(bloc, "", "", "", codeDecommissionConfigMissing)
	}

	return inceptionDecommission{vaultMigrate: m, stop: vault.StopLocalInception, disableBoot: hostDisableVaultBoot}
}

// hostDisableVaultBoot disables the unit that starts the bloc's inception
// vault when the host boots.
func hostDisableVaultBoot(ctx context.Context, bloc string) (bool, error) {
	return vaultboot.Disable(ctx, bloc, func(ctx context.Context, name string, args ...string) ([]byte, error) {
		out, err := exec.CommandContext(ctx, name, args...).Output() //nolint:gosec // fixed commands, with a unit name vaultboot validates
		if err != nil {
			return out, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
		}

		return out, nil
	})
}
