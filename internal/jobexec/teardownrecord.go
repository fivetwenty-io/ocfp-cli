package jobexec

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// tdRecordMoveName is the file in the bloc's teardown state that says a move
// of the old mgmt vault's record has begun, and whether it is finished.
const tdRecordMoveName = "vault-record-move"

// tdSafeTime is how long one run of safe may take. It is shorter than the
// verb's cancel budget, since a cancel lets a copy that has begun finish.
const tdSafeTime = 60 * time.Second

// tdSafeEnv are the only variables of the verb's environment that safe
// gets. It never gets DEBUG, with which it prints the values it copies.
var tdSafeEnv = []string{"HOME", "PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR"} //nolint:gochecknoglobals // a fixed list

// tdSafeVersion is what safe --version says for a released build.
var tdSafeVersion = regexp.MustCompile(`^safe v(\d+)\.(\d+)\.(\d+)(\S*)`)

// tdRecordKept is what a move that cannot start means for the bloc.
const tdRecordKept = "so nothing was moved; a new mgmt vault on this bastion will be refused while the old one's unseal shares and deployment record are in the inception vault"

// tdRecordMove is a move of the old mgmt vault's record, as its file holds
// it. It names no value.
type tdRecordMove struct {
	// Time is the last part of the paths that the record moves to.
	Time string `json:"time"`

	// Started is when the move began. A resumed move leaves a secret first
	// written later, which is a newer vault's.
	Started time.Time `json:"started"`

	// DisksChecked is set once the mgmt director listed no disk of the
	// vault, which a later run cannot ask of a director that is gone.
	DisksChecked bool `json:"disks_checked"`

	// Finished is set once every path has moved.
	Finished bool `json:"finished"`

	// resumed is set in the run that goes on with an earlier run's move.
	resumed bool
}

// tdRecordPath is one secret of the old vault's record, and where it goes.
type tdRecordPath struct {
	from, to string
}

// recordPaths are the secrets for which the vault's kit refuses to build a
// new vault, or which belong to the old one's shares, and where a move under
// name puts each.
func (x *teardownRun) recordPaths(name string) []tdRecordPath {
	base := vault.SecretPrefix + "/" + strings.ReplaceAll(x.mgmt, "-", "/") + "/" + x.backend
	retired := vault.RetiredSharesPath(base) + "/" + name
	record := vault.SecretPrefix + "/exodus/" + x.mgmt + "/" + x.backend

	return []tdRecordPath{
		{vault.PlainSharesPath(base), retired + "/keys"},
		{vault.HandoffPath(base), retired + "/handoff"},
		{record, record + "/retired/" + name},
	}
}

func (x *teardownRun) recordMoveFile() string { return filepath.Join(x.dir, tdRecordMoveName) }

// recordMove reads the file of the bloc's last move, or nil without one.
func (x *teardownRun) recordMove() (*tdRecordMove, error) {
	b, err := os.ReadFile(x.recordMoveFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // no file means no move
	}

	var m tdRecordMove
	if err == nil {
		err = json.Unmarshal(b, &m)
	}

	if err == nil && (m.Time == "" || m.Started.IsZero()) {
		err = errors.New("it names no time")
	}

	if err != nil {
		return nil, stepFailed(fmt.Errorf("read %s, which says whether the old mgmt vault's record was moved whole: %w", x.recordMoveFile(), err))
	}

	return &m, nil
}

func (x *teardownRun) writeRecordMove(m *tdRecordMove) error {
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("write %s: %w", tdRecordMoveName, err)
	}

	return writeWhole(x.recordMoveFile(), append(b, '\n'))
}

// checkRecordMove refuses while a move of the old vault's record is not
// finished, since the mgmt director's own teardown leaves nobody to finish
// it.
func (x *teardownRun) checkRecordMove() error {
	m, err := x.recordMove()
	if err != nil || m == nil || m.Finished {
		return err
	}

	return mgmtenv.Refuse(codeTeardownRecordUnfinished,
		"an earlier run began to move the old mgmt vault's unseal shares and deployment record aside in the inception vault and did not finish; make sure the bloc's inception vault runs, then run %s again", verbTeardownSweepMgmtDirector)
}

// retireRecord moves the unseal shares and the deployment record of the
// removed mgmt vault aside in the inception vault, with every version, so
// that its kit builds a new vault. A move that cannot start changes nothing
// and warns, and the teardown goes on. One that began must finish.
func (x *teardownRun) retireRecord(ctx context.Context) (string, int, error) {
	last, err := x.recordMove()
	if err != nil {
		return "", 0, err
	}

	var done []string

	if last != nil && !last.Finished {
		if x.dry {
			return "dry run: would finish moving the old mgmt vault's record aside under " + last.Time + ", and changed nothing", 0, nil
		}

		done, err = x.resumeRecordMove(ctx, last)
		if err != nil {
			return "", 0, err
		}
	}

	kv, held, why := x.recordStart(ctx)

	switch {
	case why != "" && x.dry:
		return "dry run: would move nothing, since " + why, 0, nil
	case why != "":
		err = x.warnRecordKept(why)
		if err != nil {
			return "", 0, err
		}

		return strings.Join(append(done, "kept the old mgmt vault's record, since "+why), "; "), 0, nil
	case len(held) == 0 && len(done) == 0:
		return "skipped, since the inception vault holds no unseal shares and no deployment record of the mgmt vault", 0, nil
	case len(held) == 0:
		return strings.Join(done, "; "), 0, nil
	}

	now := x.t.now().UTC()
	m := &tdRecordMove{Time: now.Format(tdTimeFormat), Started: now, DisksChecked: true}

	if x.dry {
		return fmt.Sprintf("dry run: would move %s aside under %s, and changed nothing", strings.Join(held, ", "), m.Time), 0, nil
	}

	err = x.writeRecordMove(m)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	moved, err := x.moveRecord(ctx, kv, m)
	if err != nil {
		return "", 0, err
	}

	return strings.Join(append(done, moved), "; "), 0, nil
}

// warnRecordKept warns that the old vault's record stays, and why.
func (x *teardownRun) warnRecordKept(why string) error {
	msg := codeTeardownRecordKept + ": " + why + ", " + tdRecordKept

	err := x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: tdStepRetireRecord, Message: msg})
	if err != nil {
		return err
	}

	return x.j.Log("stderr", msg)
}

// inceptionVersions opens the bloc's own inception vault, or says why it
// cannot.
func (x *teardownRun) inceptionVersions() (vault.VersionedKV, string) {
	kv, err := x.t.targets.open(x.inceptionTarget(), nil)
	if err != nil {
		return nil, "the inception vault cannot be reached through the safe target " + x.inceptionTarget()
	}

	versioned, ok := kv.(vault.VersionedKV)
	if !ok {
		return nil, "the inception vault gives no versions of its secrets"
	}

	return versioned, ""
}

func (x *teardownRun) inceptionTarget() string { return x.bloc + vault.InceptionTargetSuffix }

// recordWork is what the sweep of the mgmt director would do with the old
// mgmt vault's record, for the plan. A record that the sweep would keep is
// work too, and so is one that cannot be read, since a plan that left either
// out would call the bloc clean. It writes nothing.
func (x *teardownRun) recordWork(ctx context.Context) ([]string, error) {
	last, err := x.recordMove()
	if err != nil {
		return nil, err
	}

	if last != nil && !last.Finished {
		return []string{"would finish moving the old mgmt vault's unseal shares and deployment record aside in the inception vault"}, nil
	}

	_, held, why := x.recordHeld()

	switch {
	case why != "":
		return []string{"cannot tell whether the inception vault still holds the mgmt vault's unseal shares and deployment record, since " + why}, nil
	case len(held) == 0:
		return nil, nil
	}

	paths := strings.Join(held, ", ")

	why = cmp.Or(x.recordDiskKept(), x.safeTooOld(ctx))
	if why != "" {
		return []string{"would leave " + paths + " in the inception vault, since " + why}, nil
	}

	migrated, err := x.migratedHeld()
	if err != nil {
		return nil, err
	}

	line := "would move " + paths + " aside in the inception vault"
	if migrated || x.listed(x.openbao()) {
		line += " once the mgmt vault is gone"
	}

	return []string{line}, nil
}

// recordLeft says, once the mgmt director is gone, that the old vault's
// record is still there or cannot be read. No verb moves it from then on, so
// it is no verb's work.
func (x *teardownRun) recordLeft() string {
	if !x.inv.deleted {
		return ""
	}

	_, held, why := x.recordHeld()

	switch {
	case why != "":
		return "cannot tell whether the inception vault still holds the old mgmt vault's unseal shares and deployment record, since " + why
	case len(held) == 0:
		return ""
	}

	return "the inception vault still holds " + strings.Join(held, ", ") + ", which no unwind verb moves once the mgmt director is gone; a new mgmt vault on this bastion will be refused while they are there"
}

// recordStart finds what a new move would move, and says why it cannot
// start. It writes nothing.
func (x *teardownRun) recordStart(ctx context.Context) (vault.VersionedKV, []string, string) {
	kv, held, why := x.recordHeld()
	if why != "" || len(held) == 0 {
		return kv, nil, why
	}

	return kv, held, cmp.Or(x.recordVaultLeft(), x.recordMarkerHeld(), x.safeTooOld(ctx))
}

// recordHeld finds which secrets of the old vault's record the inception
// vault holds, or says why it cannot tell.
func (x *teardownRun) recordHeld() (vault.VersionedKV, []string, string) {
	kv, why := x.inceptionVersions()
	if why != "" {
		return nil, nil, why
	}

	var held []string

	for _, p := range x.recordPaths("") {
		h, err := kv.History(p.from)

		switch {
		case errors.Is(err, vault.ErrSecretNotFound):
		case errors.Is(err, vault.ErrNoVersions):
			return nil, nil, "the inception vault keeps no versions of its secrets, and a move has to keep them"
		case err != nil:
			return nil, nil, "the inception vault does not answer for " + p.from
		case h.Alive():
			held = append(held, p.from)
		}
	}

	return kv, held, ""
}

// recordVaultLeft says what is left of the old mgmt vault, whose shares
// must stay in reach while a disk of it can be brought back. The verify
// before this step has already refused over any disk that a sweep deletes.
func (x *teardownRun) recordVaultLeft() string {
	dep := x.openbao().dep

	switch {
	case x.inv.deleted:
		return "the mgmt director is gone, so nobody can tell whether a disk of " + dep + " is left"
	case x.listed(x.openbao()):
		return "the mgmt director still lists " + dep
	}

	return x.recordDiskKept()
}

// recordDiskKept says that the bloc keeps a disk of the old mgmt vault.
func (x *teardownRun) recordDiskKept() string {
	dep := x.openbao().dep

	if slices.ContainsFunc(x.inv.mgmtKeptOrphans, func(o string) bool { return strings.HasSuffix(o, " "+dep) }) {
		return "the mgmt director still holds a disk of " + dep + ", which the bloc keeps"
	}

	return ""
}

// recordMarkerHeld says whether the bloc still reads its secrets from the
// mgmt vault.
func (x *teardownRun) recordMarkerHeld() string {
	held, err := x.migratedHeld()

	switch {
	case err != nil:
		return "the bloc's vault-migrated marker cannot be read"
	case held:
		return "the bloc's vault-migrated marker still points at the mgmt vault"
	}

	return ""
}

// safeTooOld says why this host's safe cannot be trusted to copy every
// version. Since v1.28.0, it stops before it writes when it may not read one.
func (x *teardownRun) safeTooOld(ctx context.Context) string {
	const need = "the move needs safe v1.28.0 or newer"

	path, err := x.d.genesis.lookPath("safe")
	if err != nil {
		return "the safe CLI is not on this host's PATH, and " + need
	}

	cmd, cancel := x.safeCommand(ctx, path, "--version")
	defer cancel()

	out, err := cmd.Output()
	if err != nil {
		return "safe --version failed on this host, and " + need
	}

	m := tdSafeVersion.FindStringSubmatch(string(out))
	if m == nil {
		return "safe on this host names no released version, and " + need
	}

	var v [3]int
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}

	least := [3]int{1, 28, 0}

	c := slices.Compare(v[:], least[:])
	if c < 0 || (c == 0 && strings.HasPrefix(m[4], "-")) {
		return "safe on this host is v" + strings.Join(m[1:4], ".") + m[4] + ", and " + need
	}

	return ""
}

// safeCommand is safe with args. It gets only tdSafeEnv, so it takes its
// target and token from the user's .saferc alone, and a cancel of the job
// never interrupts it.
func (x *teardownRun) safeCommand(ctx context.Context, path string, args ...string) (*exec.Cmd, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tdSafeTime)

	environ := x.d.genesis.environ
	if environ == nil {
		environ = os.Environ()
	}

	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // safe, from the host's PATH, with paths this verb builds
	cmd.Env = []string{}

	for _, kv := range environ {
		if name, _, _ := strings.Cut(kv, "="); slices.Contains(tdSafeEnv, name) {
			cmd.Env = append(cmd.Env, kv)
		}
	}

	return cmd, cancel
}

// resumeRecordMove finishes the move m that an earlier run began.
func (x *teardownRun) resumeRecordMove(ctx context.Context, m *tdRecordMove) ([]string, error) {
	kv, why := x.inceptionVersions()
	if why == "" {
		why = x.safeTooOld(ctx)
	}

	if why != "" {
		return nil, refuseRecord("the move of the old mgmt vault's record that began under %s cannot go on, since %s", m.Time, why)
	}

	m.resumed = true

	moved, err := x.moveRecord(ctx, kv, m)
	if err != nil {
		return nil, err
	}

	return []string{moved}, nil
}

// refuseRecord refuses over a move that has begun, and says how to finish
// it.
func refuseRecord(format string, args ...any) error {
	return mgmtenv.Refuse(codeTeardownRecordFailed, "%s; no original was removed without a checked copy, so make sure the bloc's inception vault runs, then run %s again",
		fmt.Sprintf(format, args...), verbTeardownSweepMgmtDirector)
}

// moveRecord moves each path of m that is still in its first place, and
// marks m as finished.
func (x *teardownRun) moveRecord(ctx context.Context, kv vault.VersionedKV, m *tdRecordMove) (string, error) {
	var moved []string

	for _, p := range x.recordPaths(m.Time) {
		err := x.j.Checkpoint()
		if err != nil {
			return "", err
		}

		ok, err := x.movePath(ctx, kv, m, p)
		if err != nil {
			return "", err
		}

		if ok {
			moved = append(moved, p.from+" to "+p.to)
		}
	}

	m.Finished = true

	err := x.writeRecordMove(m)
	if err != nil {
		return "", stepFailed(err)
	}

	if len(moved) == 0 {
		return "found the move under " + m.Time + " done", nil
	}

	return "moved " + strings.Join(moved, ", and "), nil
}

// movePath copies the secret at p.from with all its versions, checks the
// copy, and only then removes the original. It reports whether there was
// anything to move. In a resumed move, a secret first written after the move
// began is a newer vault's, so the one the move is for has moved already.
func (x *teardownRun) movePath(ctx context.Context, kv vault.VersionedKV, m *tdRecordMove, p tdRecordPath) (bool, error) {
	from, err := kv.History(p.from)
	if errors.Is(err, vault.ErrSecretNotFound) || (err == nil && (!from.Alive() || (m.resumed && from.Created.After(m.Started)))) {
		return false, nil
	}

	if err != nil {
		return false, refuseRecord("the inception vault does not give the versions of %s", p.from)
	}

	// An earlier run may have been cut off between the copy and the removal.
	why, err := compareVersions(kv, p, from)
	if err != nil {
		return false, err
	}

	if why != "" {
		err = x.copyDeep(ctx, p)
		if err != nil {
			return false, err
		}

		// safe brings a deleted version back for as long as it reads it, so
		// the original is read again too.
		from, err = kv.History(p.from)
		if err != nil {
			return false, refuseRecord("the inception vault does not give the versions of %s", p.from)
		}

		why, err = compareVersions(kv, p, from)
		if err != nil {
			return false, err
		}
	}

	if why != "" {
		return false, refuseRecord("the copy of %s at %s is not whole, since %s", p.from, p.to, why)
	}

	err = kv.RemoveHistory(p.from)
	if err != nil {
		return false, refuseRecord("%s was copied to %s, but the inception vault did not remove the original", p.from, p.to)
	}

	return true, nil
}

// copyDeep has safe copy every version of p.from to p.to. What safe prints
// goes nowhere, since it can hold a value.
func (x *teardownRun) copyDeep(ctx context.Context, p tdRecordPath) error {
	path, err := x.d.genesis.lookPath("safe")
	if err != nil {
		return refuseRecord("the safe CLI is not on this host's PATH")
	}

	err = x.j.Log("stdout", "$ safe -T "+x.inceptionTarget()+" copy --deep "+p.from+" "+p.to)
	if err != nil {
		return err
	}

	cmd, cancel := x.safeCommand(ctx, path, "-T", x.inceptionTarget(), "copy", "--deep", p.from, p.to)
	defer cancel()

	err = cmd.Run()

	var exit *exec.ExitError

	switch {
	case errors.As(err, &exit):
		return refuseRecord("safe exited %d while it copied %s to %s", exit.ExitCode(), p.from, p.to)
	case err != nil:
		return refuseRecord("safe could not be run to copy %s to %s", p.from, p.to)
	}

	return nil
}

// compareVersions says how the secret at p.to differs from the versions
// from of the one at p.from, or nothing when it is a whole copy. Live
// versions are compared by a digest under a key made for this call. A
// deleted version is compared by its state alone, since reading it would
// mean bringing it back. safe fills the numbers that the vault no longer
// records with destroyed versions, which hold nothing.
func compareVersions(kv vault.VersionedKV, p tdRecordPath, from vault.History) (string, error) {
	to, err := kv.History(p.to)
	if errors.Is(err, vault.ErrSecretNotFound) {
		return "it holds nothing", nil
	}

	if err != nil {
		return "", refuseRecord("the inception vault does not give the versions of %s", p.to)
	}

	want := map[int]vault.VersionState{}
	for _, v := range from.Versions {
		want[v.Number] = v.State
	}

	for _, v := range to.Versions {
		state, ok := want[v.Number]
		delete(want, v.Number)

		if (ok && state != v.State) || (!ok && v.State != vault.VersionDestroyed) {
			return fmt.Sprintf("version %d is not in the state of the original", v.Number), nil
		}
	}

	for n, state := range want {
		if state != vault.VersionDestroyed {
			return fmt.Sprintf("version %d is missing", n), nil
		}
	}

	key := make([]byte, 32) //nolint:mnd // as long as the digest

	_, err = rand.Read(key)
	if err != nil {
		return "", refuseRecord("no key could be made to compare the copy of %s", p.from)
	}

	for _, v := range from.Versions {
		if v.State != vault.VersionAlive {
			continue
		}

		a, errA := kv.GetVersion(p.from, v.Number)
		b, errB := kv.GetVersion(p.to, v.Number)

		if errA != nil || errB != nil {
			return "", refuseRecord("the inception vault does not give version %d of %s and of its copy", v.Number, p.from)
		}

		if !vault.SameDigest(key, a, b) {
			return fmt.Sprintf("version %d differs from the original", v.Number), nil
		}
	}

	return "", nil
}
