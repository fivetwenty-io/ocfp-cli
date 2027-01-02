//go:build unix

package jobexec

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// lockHost is a state home and a deployments directory of the test's own,
// with the repositories of a bloc.
type lockHost struct {
	locks       envLocks
	deployments string
}

func newLockHost(t *testing.T) lockHost {
	t.Helper()

	return lockHost{
		locks: envLocks{stateHome: t.TempDir(), procs: noProcs, self: os.Getpid()},
		deployments: deploymentsDir(t, map[string][]string{
			"bosh": {"lab-mgmt", "lab-ocf"}, "cf": {"lab-ocf"}, "vault": {"lab-mgmt"}, "openbao": {"lab-mgmt"},
			"shield": {"lab-mgmt"}, "prometheus": {"lab-mgmt"},
		}),
	}
}

func (h lockHost) target(repo, env string) genesisTarget {
	return genesisTarget{name: env, dir: filepath.Join(h.deployments, repo)}
}

// holdLock takes the lock file in the named directory under the state home,
// as a run of another verb holds it.
func (h lockHost) holdLock(t *testing.T, dir ...string) *os.File {
	t.Helper()

	path := filepath.Join(append([]string{h.locks.stateHome}, dir...)...)
	must(t, os.MkdirAll(path, 0o700))

	f, err := os.OpenFile(filepath.Join(path, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the test's own lock
	must(t, err)
	must(t, lockOut(f))
	t.Cleanup(func() { unlockClose(f) })

	return f
}

// busyReason is the reason of a refusal with ENVIRONMENT_BUSY, and fails the
// test for any other outcome.
func busyReason(t *testing.T, err error) string {
	t.Helper()

	var refusal *mgmtenv.Refusal
	if !errors.As(err, &refusal) || refusal.Code != codeEnvironmentBusy {
		t.Fatalf("the claim gave %v, want %s", err, codeEnvironmentBusy)
	}

	return refusal.Reason
}

func TestAnEnvironmentTakesOneChangeAtATime(t *testing.T) {
	t.Parallel()

	h := newLockHost(t)

	release, err := h.locks.claim(t.Context(), h.target("cf", "lab-ocf"))
	must(t, err)

	_, err = h.locks.claim(t.Context(), h.target("cf", "lab-ocf"))
	if reason := busyReason(t, err); !strings.Contains(reason, "lab-ocf in the cf repository") {
		t.Errorf("the refusal %q does not name the environment and its repository", reason)
	}

	// The same name in another repository is another deployment, and so are
	// two services of one tier.
	for _, other := range []genesisTarget{h.target("bosh", "lab-ocf"), h.target("shield", "lab-mgmt"), h.target("prometheus", "lab-mgmt")} {
		free, err := h.locks.claim(t.Context(), other)
		if err != nil {
			t.Fatalf("%s in %s = %v, want it to start", other.name, other.dir, err)
		}

		defer free()
	}

	release()

	release, err = h.locks.claim(t.Context(), h.target("cf", "lab-ocf"))
	if err != nil {
		t.Fatalf("a claim after the release = %v", err)
	}

	release()
}

// The verbs that build and update a bloc hold locks of their own, and a
// deploy of the same environment and one of them exclude each other
// whichever starts first.
func TestAChangeAndTheVerbsThatBuildABlocExcludeEachOther(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ repo, env, state, dir string }{
		{"bosh", "lab-mgmt", "mgmt", "lab-mgmt"},
		{"bosh", "lab-ocf", "ocf", "lab-ocf"},
		{"cf", "lab-ocf", cfState, "lab-ocf"},
		{"vault", "lab-mgmt", vaultState, "lab-mgmt"},
		{"openbao", "lab-mgmt", vaultState, "lab-mgmt"},
		{"shield", "lab-mgmt", servicesState, "lab-mgmt"},
		{"cf", "lab-ocf", tdState, "lab"},
		{"vault", "lab-mgmt", tdState, "lab"},
	} {
		t.Run(c.state+" "+c.repo, func(t *testing.T) {
			t.Parallel()

			h := newLockHost(t)
			held := h.holdLock(t, c.state, c.dir)

			_, err := h.locks.claim(t.Context(), h.target(c.repo, c.env))
			busyReason(t, err)

			unlockOut(held)

			release, err := h.locks.claim(t.Context(), h.target(c.repo, c.env))
			must(t, err)

			if lockOut(held) == nil {
				t.Errorf("the %s lock could be taken during the change", c.state)
			}

			release()
			must(t, lockOut(held))
		})
	}
}

// A state directory of a mgmt director marks one that a create began, which
// the inventory then leaves alone until it is built. A deploy of a director
// that no create made must not leave that mark.
func TestAChangeLeavesNoMarkOfAMgmtCreate(t *testing.T) {
	t.Parallel()

	h := newLockHost(t)
	target := h.target("bosh", "lab-mgmt")

	release, err := h.locks.claim(t.Context(), target)
	must(t, err)
	release()

	if MgmtPending(h.locks.stateHome)(target.dir, target.name) {
		t.Error("the inventory takes the director for one that is not built")
	}
}

func TestAChangeIsRefusedWhileSomeoneRunsGenesis(t *testing.T) {
	t.Parallel()

	h := newLockHost(t)
	target := h.target("cf", "lab-ocf")

	person := mgmtProc{pid: 4242, args: []string{"genesis", "lab-ocf", "deploy", "--reason", "hunter2"}, cwd: target.dir}
	h.locks.procs = func() ([]mgmtProc, error) { return []mgmtProc{person}, nil }

	_, err := h.locks.claim(t.Context(), target)

	reason := busyReason(t, err)
	if !strings.Contains(reason, "lab-ocf") || strings.Contains(reason, "hunter2") {
		t.Errorf("the refusal %q must name the environment and none of the arguments", reason)
	}

	// The refusal gave every lock back, and a read stands aside.
	h.locks.aside = func(pid int) bool { return pid == person.pid }

	release, err := h.locks.claim(t.Context(), target)
	if err != nil {
		t.Fatalf("a claim beside a read = %v", err)
	}

	release()

	// The same name in another repository is not the environment.
	h.locks.aside = nil

	release, err = h.locks.claim(t.Context(), h.target("bosh", "lab-ocf"))
	if err != nil {
		t.Fatalf("a claim of the other deployment = %v", err)
	}

	release()
}

func TestAGenesisRunHoldsItsEnvironment(t *testing.T) {
	t.Parallel()

	f := genesisRunWith(t, verbGenesisDeploy, genesisDeployArgs(), "slow", map[string][]string{"cf": {"slow"}})
	locks := envLocks{stateHome: t.TempDir(), procs: noProcs, self: os.Getpid()}
	target := genesisTarget{name: "slow", dir: filepath.Join(f.r.deployments, "cf")}
	f.r.claim = locks.claim

	j, _ := newTestJob(t)
	during := make(chan error, 1)

	go func() {
		f.waitFor(t, "started")

		release, err := locks.claim(t.Context(), target)
		if err == nil {
			release()
		}

		during <- err

		j.cancelWithin(f.r.budget)
	}()

	_, err := f.r.run(t.Context(), j)
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("run = %v, want ErrCanceled", err)
	}

	busyReason(t, <-during)

	release, err := locks.claim(t.Context(), target)
	if err != nil {
		t.Fatalf("a claim after a canceled run = %v", err)
	}

	release()
}

// The verbs that change an environment refuse a busy one before genesis
// starts, and the ones that only read run beside the change.
func TestTheVerbsThatChangeAnEnvironmentRefuseABusyOne(t *testing.T) {
	t.Parallel()

	cf := map[string]string{envGenesisEnv: "lab-ocf", envGenesisDeployment: "lab-ocf-cf", envBOSHDeployment: "lab-ocf-cf", envBOSHErrand: "smoke-tests", envBOSHInstance: "router/0b6c1f3e", envBOSHDisk: "disk-1", envCertificatePaths: "certs/server", envGenesisDeployMode: "recreate", envBOSHResolutions: "recreate_vm"}
	director := map[string]string{
		envGenesisEnv: "lab-ocf", envBOSHResurrection: "on", envBOSHConfigType: "cloud", envBOSHUploadURL: "https://bosh.io/d/s", envBOSHDisk: "disk-1", envBOSHRelease: "cf/1.0", envBOSHStemcell: "ubuntu/1.2",
	}

	for _, c := range []struct {
		verb string
		env  map[string]string
		dir  []string
		busy bool
	}{
		{verbGenesisDeploy, cf, []string{cfState, "lab-ocf"}, true},
		{verbGenesisDeployRecreate, cf, []string{cfState, "lab-ocf"}, true},
		{verbGenesisDiff, cf, []string{cfState, "lab-ocf"}, false},
		{"bosh.recreate", cf, []string{cfState, "lab-ocf"}, true},
		{"bosh.recreate-fix", cf, []string{cfState, "lab-ocf"}, true},
		{"bosh.start", cf, []string{cfState, "lab-ocf"}, true},
		{"bosh.stop", cf, []string{cfState, "lab-ocf"}, true},
		{"bosh.disk-attach", cf, []string{cfState, "lab-ocf"}, true},
		{"bosh.disk-delete", director, []string{"ocf", "lab-ocf"}, true},
		{"bosh.release-delete", director, []string{"ocf", "lab-ocf"}, true},
		{"bosh.stemcell-delete", director, []string{"ocf", "lab-ocf"}, true},
		{"bosh.restart", cf, []string{cfState, "lab-ocf"}, true},
		{verbCertificatesRenew, cf, []string{cfState, "lab-ocf"}, true},
		{verbCertificatesIssue, cf, []string{cfState, "lab-ocf"}, true},
		{"bosh.errand", cf, []string{cfState, "lab-ocf"}, true},
		{"bosh.cloudcheck", cf, []string{cfState, "lab-ocf"}, false},
		{"bosh.cloudcheck-fix", cf, []string{cfState, "lab-ocf"}, true},
		{"bosh.cloudcheck-resolve", cf, []string{cfState, "lab-ocf"}, true},
		{"bosh.cleanup", director, []string{"ocf", "lab-ocf"}, true},
		{"bosh.resurrection", director, []string{"ocf", "lab-ocf"}, true},
		{"bosh.configs-upload", director, []string{"ocf", "lab-ocf"}, true},
		{"bosh.upload-release", director, []string{"ocf", "lab-ocf"}, true},
		{"bosh.upload-stemcell", director, []string{"ocf", "lab-ocf"}, true},
	} {
		t.Run(c.verb, func(t *testing.T) {
			t.Parallel()

			h := lockHost{locks: envLocks{stateHome: t.TempDir()}}
			h.holdLock(t, c.dir...)

			g := startGenesisVerbAt(t, h.locks.stateHome, c.verb, c.env, blocRepos())

			code, lines := g.wait(t)
			refused := slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "stderr: "+codeEnvironmentBusy+": ") })

			if refused != c.busy || (code == 0) == c.busy || (genesisFake{out: g.out}).ran(t) == c.busy {
				t.Errorf("%s exited %d with %q, want busy %t", c.verb, code, lines, c.busy)
			}
		})
	}
}

// A save of an environment's file is refused while the environment is
// changed, and so is a save of a file that several environments share while
// any one of them is.
func TestASaveIsRefusedWhileItsEnvironmentIsChanged(t *testing.T) {
	t.Parallel()

	deployments := deploymentsDir(t, map[string][]string{"cf": {"lab", "lab-ocf", "other-ocf"}, "bosh": {"lab-ocf"}})

	for _, c := range []struct {
		path string
		busy bool
	}{
		{"cf/lab-ocf.yml", true},
		{"cf/lab.yml", true},
		{"cf/ops/scale.yml", true},
		{"cf/other-ocf.yml", false},
		{"bosh/lab-ocf.yml", false},
	} {
		locks := envLocks{stateHome: t.TempDir(), procs: noProcs, self: os.Getpid()}

		release, err := locks.claim(t.Context(), genesisTarget{name: "lab-ocf", dir: filepath.Join(deployments, "cf")})
		must(t, err)

		free, err := locks.claimFile(t.Context(), deployments, c.path)
		if c.busy {
			busyReason(t, err)
		} else {
			must(t, err)
			free()
		}

		release()

		free, err = locks.claimFile(t.Context(), deployments, c.path)
		if err != nil {
			t.Errorf("%s after the change ended = %v", c.path, err)

			continue
		}

		free()
	}
}
