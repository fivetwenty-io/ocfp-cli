package jobexec

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

func TestMgmtCreateIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbMgmtCreate]
	if !ok {
		t.Fatalf("the verb table lacks %s", verbMgmtCreate)
	}

	if v.cancelBudget != 90*time.Second || v.run == nil {
		t.Errorf("%s has the cancel budget %s, want 90s, and a run function", verbMgmtCreate, v.cancelBudget)
	}
}

func TestHostMgmtCreateWiresTheHost(t *testing.T) {
	t.Parallel()

	m := hostMgmtCreate()
	if m.bloc == nil || m.inputs == nil || m.probe == nil || m.procs == nil || m.boshProcs == nil || m.commit == nil || m.fetch == nil || m.self != os.Getpid() {
		t.Errorf("hostMgmtCreate left a host function unset: %+v", m)
	}

	if m.stateHome != config.StateHome() || m.genesis.budget != mgmtCreateBudget || m.genesis.interrupter == nil || m.genesis.lookPath == nil {
		t.Errorf("hostMgmtCreate genesis template %+v, state home %s", m.genesis, m.stateHome)
	}
}

func TestBlocAtReadsTheEnrollment(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if _, err := blocAt(dir); err == nil {
		t.Error("a missing bloc file read")
	}

	must(t, os.WriteFile(filepath.Join(dir, "bloc"), []byte("ocfp-lab-x\n"), 0o600))

	if bloc, err := blocAt(dir); err != nil || bloc != "ocfp-lab-x" {
		t.Errorf("blocAt = %q, %v", bloc, err)
	}

	must(t, os.WriteFile(filepath.Join(dir, "bloc"), []byte("../etc\n"), 0o600))

	if _, err := blocAt(dir); err == nil {
		t.Error("an invalid bloc name read")
	}
}

func TestMgmtOverridesReadsTheRawMap(t *testing.T) {
	t.Parallel()

	withMgmt := func(v any) *config.Config {
		return &config.Config{Deployments: config.NewDeploymentSettings("", map[string]*config.DeploymentEntry{
			"bosh": {Mode: config.DeploymentModeRelease, Raw: map[string]any{"mode": "release", "mgmt": v}},
		})}
	}

	for name, cfg := range map[string]*config.Config{
		"no config":      nil,
		"no deployments": {},
		"no mgmt":        withMgmt(nil),
	} {
		if got, err := mgmtOverrides(cfg); err != nil || got != nil {
			t.Errorf("%s: mgmtOverrides = %v, %v", name, got, err)
		}
	}

	for _, v := range []any{map[string]any{"vmid_range_start": 3200}, map[any]any{"vmid_range_start": 3200}} {
		got, err := mgmtOverrides(withMgmt(v))
		if err != nil || got["vmid_range_start"] != 3200 {
			t.Errorf("mgmtOverrides(%T) = %v, %v", v, got, err)
		}
	}

	for _, v := range []any{"a string", map[any]any{1: "x"}} {
		_, err := mgmtOverrides(withMgmt(v))
		wantMgmtRefusal(t, err, mgmtenv.CodeConfigMissing)
	}
}

// gitCommit commits only the env file, and leaves whatever else is staged.
func TestGitCommitCommitsOnlyTheEnvFile(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on this host")
	}

	repo := t.TempDir()
	git := func(args ...string) string {
		t.Helper()

		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")

		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v: %s", args, err, out)
		}

		return string(out)
	}

	git("init", "-q")
	must(t, os.WriteFile(filepath.Join(repo, "other.yml"), []byte("other\n"), 0o600))
	git("add", "other.yml")
	must(t, os.WriteFile(filepath.Join(repo, "ocfp-lab-x-mgmt.yml"), []byte("env\n"), 0o600))

	must(t, gitCommit(t.Context(), repo, "ocfp-lab-x-mgmt.yml"))

	if files := git("show", "--name-only", "--format=%an %s", "HEAD"); files != "ocfp Render ocfp-lab-x-mgmt.yml from the bloc config and vault\n\nocfp-lab-x-mgmt.yml\n" {
		t.Errorf("the commit holds %q", files)
	}

	if staged := git("diff", "--cached", "--name-only"); strings.TrimSpace(staged) != "other.yml" {
		t.Errorf("staged after the commit %q", staged)
	}
}

func TestProbeTCPFindsAListener(t *testing.T) {
	t.Parallel()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	must(t, err)

	addr := l.Addr().String()

	if !probeTCP(t.Context(), addr) {
		t.Error("the probe missed a listener")
	}

	must(t, l.Close())

	// A freed port can be bound again by a parallel test before a second
	// dial, so the closed case dials port zero, which no listener holds.
	if probeTCP(t.Context(), "127.0.0.1:0") {
		t.Error("the probe found a closed port")
	}
}
