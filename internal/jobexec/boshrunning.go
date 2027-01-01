package jobexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// A cancel can end genesis and leave bosh, or the CPI that bosh started,
// still at work on the director's VM. Neither holds a lock of ocfp's, so
// the busy checks look for them among the host's processes too.

// checkNoCreateEnv refuses with code while a create-env or a delete-env of
// the env at paths, or the CPI of one of its installations, still runs on
// the host. self and aside leave processes out as the genesis check does,
// and states names the env's state files beyond those at paths.
//
// A run that cannot check starts nothing either, since a wrong "nothing
// runs" would start a second run beside the first. That is a plain error and
// no refusal, because a busy code tells people to wait, and waiting clears
// neither a process list that cannot be read nor a broken state file. A
// reason names a process by its kind and id alone, since its arguments may
// hold a secret.
func checkNoCreateEnv(code string, list func() ([]mgmtProc, error), self int, aside func(pid int) bool, paths mgmtPaths, states ...string) error {
	unchecked := func(err error) error {
		return fmt.Errorf("could not check whether a create-env of %s still runs on this host, so this run starts nothing: %w", paths.env, err)
	}

	if list == nil {
		return unchecked(errors.New("no process list"))
	}

	procs, err := list()
	if err != nil {
		return unchecked(err)
	}

	installations, broken := installationDirs(append(paths.createEnvStates(), states...))

	// unnamed is a CPI that no state names, which matters only when a state
	// that might name it is broken. A broken state alone is passed over, or
	// an old attempt would hold the env for good.
	unnamed := 0

	for _, p := range procs {
		if p.pid == self || aside != nil && aside(p.pid) {
			continue
		}

		kind := createEnvKind(p.args, paths.env, installations)
		if kind != "" {
			return mgmtenv.Refuse(code, "%s of %s is still running as process %d, so this run starts nothing; wait until it has ended", kind, paths.env, p.pid)
		}

		if broken != "" && slices.ContainsFunc(p.args, func(a string) bool { return strings.Contains(a, installationsDir) }) {
			unnamed = p.pid
		}
	}

	if unnamed != 0 {
		return unchecked(fmt.Errorf("a CPI runs as process %d, and the state file %s can't be read, so the CPI may be this env's", unnamed, broken))
	}

	return nil
}

// createEnvKind says what the process with args is doing to env, or nothing.
// bosh is known by its command and the name of env's state file, and the CPI
// by the directory of one of env's installations.
func createEnvKind(args []string, env string, installations []string) string {
	stateFile := slices.ContainsFunc(args, func(a string) bool {
		base := filepath.Base(strings.TrimPrefix(a, "--state="))

		return base == env+"-state.json" || base == env+"-state.yml"
	})

	for _, verb := range []string{"create-env", "delete-env"} {
		if stateFile && slices.Contains(args, verb) {
			return "a bosh " + verb
		}
	}

	for _, dir := range installations {
		if slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, dir) }) {
			return "the CPI"
		}
	}

	return ""
}

// createEnvStates are the places on the host where a create-env state of the
// env may be.
func (p mgmtPaths) createEnvStates() []string {
	states := append([]string{filepath.Join(p.cache(), p.stateName())}, p.manifestStates()...)

	// Glob fails only on a malformed pattern, and then there is no attempt
	// to read.
	attempts, _ := filepath.Glob(filepath.Join(p.state, mgmtAttemptPrefix+"*", p.stateName()))

	return append(states, attempts...)
}

// installationsDir is the part of a path that every installation of bosh's
// is under.
const installationsDir = "/.bosh/installations/"

// installationDirs is the part of a CPI's path that names each installation
// that states record. broken names a state that is there and cannot be read
// or does not parse, and is empty when there is none. A state that parses
// and records no installation is whole: bosh saves the id before it runs a
// CPI, so no CPI runs for such a state.
func installationDirs(states []string) (dirs []string, broken string) {
	for _, file := range states {
		raw, err := os.ReadFile(file) //nolint:gosec // the env's own state files
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		var state struct {
			InstallationID string `json:"installation_id"`
		}

		if err != nil || json.Unmarshal(raw, &state) != nil {
			broken = file

			continue
		}

		if state.InstallationID != "" {
			dirs = append(dirs, installationsDir+state.InstallationID+"/")
		}
	}

	return dirs, broken
}

// hostBoshProcs lists the processes that checkNoCreateEnv reads. A host that
// is not Linux has no proc file system, so there they are what ps lists,
// with no limit on the length of a command line. Only development runs on
// such a host.
func hostBoshProcs() ([]mgmtProc, error) {
	if runtime.GOOS == "linux" {
		return strictProcs("/proc")
	}

	out, err := exec.Command("ps", "-Awwo", "pid=,args=").Output() //nolint:noctx // ps returns at once
	if err != nil {
		return nil, fmt.Errorf("run ps: %w", err)
	}

	return parseProcs(out), nil
}

// strictProcs lists the processes of the proc file system mounted at root,
// and fails rather than list fewer than it holds. A process that ends while
// it is read, or that has no command line, is passed over.
func strictProcs(root string) ([]mgmtProc, error) {
	// An empty directory where proc is not mounted would read as a host
	// that runs nothing.
	_, err := os.ReadFile(filepath.Join(root, "self", "cmdline")) //nolint:gosec // a fixed file of the proc file system
	if err != nil {
		return nil, fmt.Errorf("read this process in %s: %w", root, err)
	}

	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", root, err)
	}

	var procs []mgmtProc

	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}

		raw, err := os.ReadFile(filepath.Join(root, e.Name(), "cmdline")) //nolint:gosec // a fixed file of the proc file system
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("read the command line of process %d: %w", pid, err)
		}

		args := parseCmdline(raw)
		if len(args) > 0 {
			procs = append(procs, mgmtProc{pid: pid, args: args})
		}
	}

	return procs, nil
}
