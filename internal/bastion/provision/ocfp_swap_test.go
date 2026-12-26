package provision

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// What a stand-in's 'worker when-idle' does.
const (
	idleRuns    = `shift 3; echo "CHECKER" >> "CALLS"; exec "$@"`
	idleBusy    = `echo "CHECKER" >> "CALLS"; echo "worker-busy: job"; exit 0`
	idleUpgrade = `echo "CHECKER" >> "CALLS"; echo "worker-busy: upgrade"; exit 0`
	idleFails   = `echo "CHECKER" >> "CALLS"; echo "the lock can't be read" >&2; exit 1`
)

// standIn is an ocfp for the swap's tests. idle is what its 'worker
// when-idle' does, or empty for one that lacks the command.
type standIn struct {
	name   string
	idle   string
	enroll bool
	broken bool
}

func (s standIn) script(calls string) string {
	if s.broken {
		return "#!/bin/sh\necho 'cannot run here' >&2\nexit 126\n"
	}

	b := "#!/bin/sh\nif [ \"$1\" = --no-log ]; then shift; fi\ncase \"$*\" in\n" +
		"  version) echo 'OCFP CLI v0.1.0 (" + s.name + ")' ;;\n"

	if s.enroll {
		b += "  'worker enroll prepare --help') echo '      --start   start the service' ;;\n"
	}

	if s.idle != "" {
		idle := strings.NewReplacer("CHECKER", s.name, "CALLS", calls).Replace(s.idle)
		b += "  'worker when-idle --help') echo '  ocfp worker when-idle -- COMMAND [ARG...]' ;;\n" +
			"  'worker when-idle -- '*) " + idle + " ;;\n"
	}

	return b + "  *) exit 2 ;;\nesac\n"
}

// sudoStandIn drops the owner flags that only root may pass to install,
// logs what it runs, and fails the commands that start with $SUDO_FAILS.
const sudoStandIn = `#!/bin/bash
echo "$*" >> "${SUDO_LOG:-/dev/null}"
case "$*
" in
    "${SUDO_FAILS:-none}"*) echo "refused" >&2; exit 1 ;;
esac
if [ "$1" = install ]; then
    shift; args=()
    while [ $# -gt 0 ]; do case "$1" in -o|-g) shift 2 ;; *) args+=("$1"); shift ;; esac; done
    exec install "${args[@]}"
fi
exec "$@"
`

// writeSudo puts the sudo stand-in on a PATH of its own and returns it.
func writeSudo(t *testing.T, dir string) string {
	t.Helper()

	stubs := filepath.Join(dir, "stubs")
	writeScript(t, filepath.Join(stubs, "sudo"), sudoStandIn)

	return "PATH=" + stubs + string(os.PathListSeparator) + os.Getenv("PATH")
}

func writeScript(t *testing.T, path, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(body), 0o700); err != nil { // #nosec G306 -- an executable stand-in
		t.Fatal(err)
	}
}

// swapRig is a bastion for one run of the upload's install script.
type swapRig struct {
	dir, bin, owner, upload, calls, sudoLog string
	env                                     []string
	digest                                  string
	forWorker                               bool
}

// newSwapRig sets up a bastion that runs installed, or no ocfp when
// installed is nil, and an upload of next beside it.
func newSwapRig(t *testing.T, installed *standIn, next standIn) *swapRig {
	t.Helper()

	for _, tool := range []string{"bash", "sha256sum", "mktemp", "find", "stat"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}

	dir := t.TempDir()
	r := &swapRig{
		dir: dir, bin: filepath.Join(dir, "bin", "ocfp"), owner: filepath.Join(dir, "data", "ocfp-owner"),
		upload: filepath.Join(dir, "upload"), calls: filepath.Join(dir, "calls"), sudoLog: filepath.Join(dir, "sudo.log"),
	}
	r.env = append(os.Environ(), writeSudo(t, dir), "SUDO_LOG="+r.sudoLog)

	if err := os.MkdirAll(filepath.Dir(r.bin), 0o750); err != nil {
		t.Fatal(err)
	}

	if installed != nil {
		writeScript(t, r.bin, installed.script(r.calls))
	}

	body := next.script(r.calls)
	if err := os.WriteFile(r.upload, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256([]byte(body))
	r.digest = hex.EncodeToString(sum[:])

	return r
}

// withRecord gives the bastion the owner record's directory.
func (r *swapRig) withRecord(t *testing.T) *swapRig {
	t.Helper()

	if err := os.MkdirAll(r.owner, 0o750); err != nil {
		t.Fatal(err)
	}

	return r
}

func (r *swapRig) run(t *testing.T) (string, error) {
	t.Helper()

	script, err := GenerateOCFPUploadInstallScript(r.upload, r.digest, r.forWorker)
	if err != nil {
		t.Fatal(err)
	}

	script = strings.ReplaceAll(script, OCFPInstallPath, r.bin)
	script = strings.ReplaceAll(script, ownerrecord.DefaultDir, r.owner)

	path := filepath.Join(r.dir, "run.sh")
	writeScript(t, path, "#!/bin/bash\nset -euo pipefail\n"+
		"log_info() { echo \"INFO $*\"; }; log_success() { echo \"OK $*\"; }; log_warning() { echo \"WARN $*\"; }; log_error() { echo \"ERROR $*\"; }\n"+
		script+"\n")

	cmd := exec.Command("bash", path) // #nosec G204 -- a script under t.TempDir
	cmd.Env = r.env

	out, err := cmd.CombinedOutput()

	return string(out), err
}

// checkClean fails when a run left the upload or a new file behind.
func (r *swapRig) checkClean(t *testing.T) {
	t.Helper()

	left, err := filepath.Glob(filepath.Join(filepath.Dir(r.bin), ".ocfp.new.*"))
	if err != nil {
		t.Fatal(err)
	}

	if len(left) != 0 {
		t.Errorf("the run left %v", left)
	}

	if _, err := os.Stat(r.upload); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the run left the upload: %v", err)
	}
}

func readOr(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path) // #nosec G304 -- a path under t.TempDir
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}

	return string(b)
}

func TestOCFPSwap_ReplacesTheOCFPWhileNoJobRuns(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		installed *standIn
		next      standIn
		record    bool
		checker   string
	}{
		{"the new one checks", &standIn{name: "old", idle: idleBusy}, standIn{name: "new", idle: idleRuns}, true, "new\n"},
		{"the installed one checks for an older one", &standIn{name: "old", idle: idleRuns}, standIn{name: "new"}, true, "old\n"},
		{"neither checks and no worker was set up", &standIn{name: "old"}, standIn{name: "new"}, false, ""},
		{"a bastion with no ocfp", nil, standIn{name: "new", idle: idleRuns}, false, "new\n"},
		{"a bastion with no ocfp and no check", nil, standIn{name: "new"}, false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := newSwapRig(t, tc.installed, tc.next)
			if tc.record {
				r.withRecord(t)
			}

			out, err := r.run(t)
			if err != nil {
				t.Fatalf("the swap failed: %v\n%s", err, out)
			}

			if got := readOr(t, r.bin); got != tc.next.script(r.calls) {
				t.Errorf("the new ocfp is not in place\n%s", out)
			}

			if got := readOr(t, r.calls); got != tc.checker {
				t.Errorf("the job check ran in %q, want %q", got, tc.checker)
			}

			info, err := os.Stat(r.bin)
			if err != nil {
				t.Fatal(err)
			}

			if info.Mode().Perm() != 0o755 {
				t.Errorf("mode = %v, want 0755", info.Mode().Perm())
			}

			r.checkClean(t)
		})
	}
}

// A check that fails leaves the installed ocfp exactly as it was, down to
// its inode, and removes the new file.
func TestOCFPSwap_LeavesTheInstalledOCFPWhenACheckFails(t *testing.T) {
	t.Parallel()

	good := standIn{name: "new", idle: idleRuns, enroll: true}

	cases := []struct {
		name    string
		old     standIn
		next    standIn
		set     func(*testing.T, *swapRig)
		says    string
		checker string
	}{
		{
			"another digest", standIn{name: "old"}, good,
			func(_ *testing.T, r *swapRig) { r.digest = testDigest("another") }, "SHA-256", "",
		},
		{"one that can't run", standIn{name: "old"}, standIn{broken: true}, nil, "cannot run here", ""},
		{
			"no 'worker enroll' for the worker's setup", standIn{name: "old", idle: idleRuns}, standIn{name: "new", idle: idleRuns},
			func(_ *testing.T, r *swapRig) { r.forWorker = true }, "worker enroll", "",
		},
		{
			"no 'worker when-idle' for the worker's setup", standIn{name: "old", idle: idleRuns}, standIn{name: "new", enroll: true},
			func(_ *testing.T, r *swapRig) { r.forWorker = true }, "worker when-idle", "",
		},
		{"a job check that fails", standIn{name: "old"}, standIn{name: "new", idle: idleFails}, nil, "the lock can't be read", "new\n"},
		{
			"no check and a worker that was set up", standIn{name: "old"}, standIn{name: "new"},
			nil, "bastion.ocfpCli.version", "",
		},
		{
			"no check and a record that can't be read", standIn{name: "old"}, standIn{name: "new"},
			func(_ *testing.T, r *swapRig) {
				r.env = append(r.env, "SUDO_FAILS=env")
			}, "could not be read (refused)", "",
		},
		{
			"a rename that fails", standIn{name: "old"}, good,
			func(_ *testing.T, r *swapRig) { r.env = append(r.env, "SUDO_FAILS=mv") }, "refused", "new\n",
		},
		{
			"a new file that can't be synced", standIn{name: "old"}, good,
			func(_ *testing.T, r *swapRig) { r.env = append(r.env, "SUDO_FAILS=sync") }, "refused", "",
		},
		{
			"a full disk", standIn{name: "old"}, good,
			func(_ *testing.T, r *swapRig) { r.env = append(r.env, "SUDO_FAILS=cp") }, "refused", "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := newSwapRig(t, &tc.old, tc.next).withRecord(t)
			if tc.set != nil {
				tc.set(t, r)
			}

			before, err := os.Stat(r.bin)
			if err != nil {
				t.Fatal(err)
			}

			out, err := r.run(t)
			if err == nil {
				t.Fatalf("the swap went ahead\n%s", out)
			}

			if !strings.Contains(out, tc.says) {
				t.Errorf("the refusal does not say %q\n%s", tc.says, out)
			}

			if !strings.Contains(out, "ocfp on the bastion was not changed") {
				t.Errorf("the refusal does not say that nothing changed\n%s", out)
			}

			after, err := os.Stat(r.bin)
			if err != nil {
				t.Fatal(err)
			}

			if !os.SameFile(before, after) || after.Mode() != before.Mode() || readOr(t, r.bin) != tc.old.script(r.calls) {
				t.Error("the installed ocfp changed")
			}

			if got := readOr(t, r.calls); got != tc.checker {
				t.Errorf("the job check ran in %q, want %q", got, tc.checker)
			}

			r.checkClean(t)
		})
	}
}

// A running job isn't a failure. The script keeps the installed ocfp,
// prints the line that ParseBusy reads, and succeeds.
func TestOCFPSwap_KeepsTheInstalledOCFPBesideAJob(t *testing.T) {
	t.Parallel()

	for idle, want := range map[string]string{idleBusy: workerunit.BusyJob, idleUpgrade: workerunit.BusyUpgrade} {
		old := standIn{name: "old"}
		r := newSwapRig(t, &old, standIn{name: "new", idle: idle}).withRecord(t)

		out, err := r.run(t)
		if err != nil {
			t.Fatalf("a running job failed the script: %v\n%s", err, out)
		}

		if got := workerunit.ParseBusy(out); got != want {
			t.Errorf("ParseBusy = %q, want %q\n%s", got, want, out)
		}

		if strings.Contains(out, "OK Installed") {
			t.Errorf("the script says that it installed the new ocfp\n%s", out)
		}

		if readOr(t, r.bin) != old.script(r.calls) {
			t.Error("the installed ocfp changed")
		}

		r.checkClean(t)
	}
}

// The new file is on disk before the rename, and the directory is synced
// after it.
func TestOCFPSwap_SyncsTheFileAndThenTheRename(t *testing.T) {
	t.Parallel()

	r := newSwapRig(t, nil, standIn{name: "new", idle: idleRuns})

	out, err := r.run(t)
	if err != nil {
		t.Fatalf("the swap failed: %v\n%s", err, out)
	}

	var steps []string

	for line := range strings.Lines(readOr(t, r.sudoLog)) {
		verb, _, _ := strings.Cut(line, " ")
		if verb == "sync" && strings.TrimSpace(line) == "sync -- "+filepath.Dir(r.bin) {
			verb = "sync the directory"
		}

		switch verb {
		case "cp", "sync", "mv", "sync the directory":
			steps = append(steps, verb)
		}
	}

	if got := strings.Join(steps, ", "); got != "cp, sync, mv, sync the directory" {
		t.Errorf("steps = %s", got)
	}
}

// A rename that can't be synced has still happened, so the script says so
// and doesn't claim that the installed ocfp stayed.
func TestOCFPSwap_SaysWhenTheRenameIsNotSynced(t *testing.T) {
	t.Parallel()

	next := standIn{name: "new", idle: idleRuns}
	r := newSwapRig(t, &standIn{name: "old"}, next)
	r.env = append(r.env, "SUDO_FAILS=sync -- "+filepath.Dir(r.bin)+"\n")

	out, err := r.run(t)
	if err != nil {
		t.Fatalf("the swap failed: %v\n%s", err, out)
	}

	if !strings.Contains(out, OCFPUnsyncedMarker+"\n") {
		t.Errorf("the script does not report the failed sync\n%s", out)
	}

	if readOr(t, r.bin) != next.script(r.calls) {
		t.Error("the new ocfp is not in place")
	}

	r.checkClean(t)
}

// A cut run's file is removed once it is too old to be a live run's, and a
// file that may still be live stays.
func TestOCFPSwap_RemovesOnlyAnOldLeftover(t *testing.T) {
	t.Parallel()

	r := newSwapRig(t, &standIn{name: "old"}, standIn{name: "new", idle: idleRuns})
	stale := filepath.Join(filepath.Dir(r.bin), ".ocfp.new.stale")
	live := filepath.Join(filepath.Dir(r.bin), ".ocfp.new.live")

	writeScript(t, stale, "half a file")
	writeScript(t, live, "another init's file")

	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, past, past); err != nil {
		t.Fatal(err)
	}

	out, err := r.run(t)
	if err != nil {
		t.Fatalf("the swap failed: %v\n%s", err, out)
	}

	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leftover is still there: %v", err)
	}

	if got := readOr(t, live); got != "another init's file" {
		t.Errorf("another init's file changed to %q", got)
	}
}

// Callers that start ocfp over and over while it is replaced always find a
// whole one that runs.
func TestOCFPSwap_CallersAlwaysFindAWholeOCFP(t *testing.T) {
	t.Parallel()

	r := newSwapRig(t, &standIn{name: "old", idle: idleRuns}, standIn{name: "new", idle: idleRuns})
	body := readOr(t, r.upload)

	stop := make(chan struct{})
	failed := make(chan string, 1)

	go func() {
		defer close(failed)

		for {
			select {
			case <-stop:
				return
			default:
			}

			var stderr bytes.Buffer

			cmd := exec.Command(r.bin, "version") // #nosec G204 -- a stand-in under t.TempDir
			cmd.Stderr = &stderr

			if err := cmd.Run(); err != nil {
				failed <- err.Error() + ": " + stderr.String()

				return
			}
		}
	}()

	for range 5 {
		if err := os.WriteFile(r.upload, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		if out, err := r.run(t); err != nil {
			t.Fatalf("the swap failed: %v\n%s", err, out)
		}
	}

	close(stop)

	if why, ok := <-failed; ok {
		t.Errorf("a caller could not start ocfp: %s", why)
	}
}

// Both install paths go through the one swap, and neither writes at the
// installed path itself.
func TestOCFPSwap_IsTheOnlyWayIn(t *testing.T) {
	t.Parallel()

	upload, err := GenerateOCFPUploadInstallScript("/tmp/ocfp-upload-1", testDigest("x"), false)
	if err != nil {
		t.Fatal(err)
	}

	swap := strings.Join(ocfpSwapFunctions(), "\n")

	for name, script := range map[string]string{
		"release": mustScript(t, testRelease(), false), "forced release": mustScript(t, testRelease(), true), "upload": upload,
	} {
		if strings.Count(script, swap) != 1 {
			t.Errorf("%s: the script does not hold the shared swap once", name)
		}

		rest := strings.Replace(script, swap, "", 1)
		if !strings.Contains(rest, "ocfp_swap ") {
			t.Errorf("%s: the script does not call the shared swap", name)
		}

		for _, banned := range []string{"sudo mv", "sudo install -m 0755", "sudo cp", "chmod +x"} {
			if strings.Contains(rest, banned) {
				t.Errorf("%s: the script holds %q outside the shared swap", name, banned)
			}
		}
	}
}

func TestGenerateOCFPUploadInstallScript_RefusesABadDigest(t *testing.T) {
	t.Parallel()

	for _, digest := range []string{"", "x", testDigest("x") + "'"} {
		if script, err := GenerateOCFPUploadInstallScript("/tmp/x", digest, false); !errors.Is(err, ErrOCFPReleaseInvalid) || script != "" {
			t.Errorf("%q: got %v and a %d-byte script", digest, err, len(script))
		}
	}
}
