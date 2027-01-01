//go:build linux

// Genesis runs the BOSH CLI on a pseudo-terminal, through util-linux
// script(1). This test puts a real script between the two.

package jobexec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// needScript skips the test where there is no util-linux script.
func needScript(t *testing.T) {
	t.Helper()

	out, err := exec.CommandContext(context.Background(), "script", "--version").Output()
	if err != nil || !strings.Contains(string(out), "util-linux") {
		t.Skip("no util-linux script here")
	}

	t.Logf("%s", strings.TrimSpace(string(out)))
}

// A cancel leaves no bosh process running, though it runs under script, in a
// session that the group's interrupt does not reach. It holds whatever shell
// the host names, because the verb's process always gets bash. A shell that
// stays as bosh's parent, as dash does, would take the signal in its place.
func TestGenesisDeployCancelEndsBoshUnderScript(t *testing.T) {
	needScript(t)

	for _, c := range []struct {
		name  string
		shell string
	}{
		{name: "the host's shell is sh", shell: "/bin/sh"},
		{name: "the host names no shell"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SHELL", c.shell) // restores the shell after the case

			if c.shell == "" {
				must(t, os.Unsetenv("SHELL"))
			}

			cancelBoshUnderScript(t)
		})
	}
}

func cancelBoshUnderScript(t *testing.T) {
	t.Helper()
	t.Setenv("STANDIN_BOSH_BIN", os.Args[0])

	const env = "script-cli"

	g := startGenesisVerb(t, verbGenesisDeploy, map[string]string{envGenesisEnv: env}, map[string][]string{"ocf": {env}})

	// A failed run must not leave the stand-in behind.
	t.Cleanup(func() {
		data, err := os.ReadFile(filepath.Join(g.out, "bosh-pid"))
		if err != nil {
			return
		}

		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	genesisFake{out: g.out}.waitFor(t, "started")

	if got := shellEntries(t, parentOf(t, g.recorded(t, "genesis-pid")[0])); !slices.Equal(got, []string{"SHELL=/bin/bash"}) {
		t.Errorf("the verb's process got the shell entries %q, want SHELL=/bin/bash alone", got)
	}

	remaining := (20 * time.Second).Milliseconds()

	must(t, writeControl(g.proc.stdin, control{Type: controlCancel, RemainingMs: &remaining}))

	g.wait(t)
	g.wantGone(t, "genesis-pid", "script-pid", "bosh-pid")
}

// parentOf is the pid of the parent of the process pid.
func parentOf(t *testing.T, pid string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("/proc", pid, "stat")) //nolint:gosec // procfs
	must(t, err)

	// The fields after the command's closing parenthesis are the state and
	// then the parent's pid.
	fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	if len(fields) < 2 {
		t.Fatalf("no parent in the stat of pid %s", pid)
	}

	return fields[1]
}

// shellEntries is every SHELL entry that the process pid was started with.
func shellEntries(t *testing.T, pid string) []string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join("/proc", pid, "environ")) //nolint:gosec // procfs
	must(t, err)

	var out []string

	for kv := range strings.SplitSeq(string(data), "\x00") {
		if strings.HasPrefix(kv, "SHELL=") {
			out = append(out, kv)
		}
	}

	return out
}
