//go:build linux

// Genesis runs the BOSH CLI on a pseudo-terminal, through util-linux
// script(1). This test puts a real script between the two.

package jobexec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// needScript skips the test where there is no util-linux script, and sets the
// shell that script runs its command with, as a login session would.
func needScript(t *testing.T) {
	t.Helper()

	out, err := exec.CommandContext(context.Background(), "script", "--version").Output()
	if err != nil || !strings.Contains(string(out), "util-linux") {
		t.Skip("no util-linux script here")
	}

	t.Logf("%s", strings.TrimSpace(string(out)))
	t.Setenv("SHELL", "/bin/bash")
}

// A cancel leaves no bosh process running, though it runs under script, in a
// session that the group's interrupt does not reach.
func TestGenesisDeployCancelEndsBoshUnderScript(t *testing.T) {
	needScript(t)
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

	remaining := (20 * time.Second).Milliseconds()

	must(t, writeControl(g.proc.stdin, control{Type: controlCancel, RemainingMs: &remaining}))

	g.wait(t)
	g.wantGone(t, "genesis-pid", "script-pid", "bosh-pid")
}
