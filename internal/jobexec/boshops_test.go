//go:build unix

package jobexec

import (
	"maps"
	"strings"
	"testing"
	"time"
)

// boshOps are the operation verbs, each with what builds its command.
var boshOps = map[string]func(boshValue) ([]string, error){
	"bosh.recreate": boshRecreateArgs, "bosh.recreate-fix": boshRecreateFixArgs, "bosh.errand": boshErrandArgs, "bosh.cloudcheck-resolve": boshCloudCheckResolveArgs,
	"bosh.cloudcheck": boshCloudCheckArgs, "bosh.cloudcheck-fix": boshCloudCheckFixArgs,
	"bosh.cleanup": boshCleanupArgs, "bosh.resurrection": boshResurrectionArgs,
	"bosh.configs-upload": boshConfigsUploadArgs, "bosh.upload-release": boshUploadReleaseArgs,
	"bosh.upload-stemcell": boshUploadStemcellArgs,
	"bosh.start":           boshStartArgs, "bosh.stop": boshStopArgs,
	"bosh.release-delete": boshReleaseDeleteArgs, "bosh.stemcell-delete": boshStemcellDeleteArgs,
	"bosh.disk-delete": boshDiskDeleteArgs, "bosh.disk-attach": boshDiskAttachArgs,
	"bosh.restart": boshRestartArgs, "bosh.task-cancel": boshTaskCancelArgs,
}

func TestBOSHOperationVerbsAreRegistered(t *testing.T) {
	t.Parallel()

	for name := range boshOps {
		v, ok := verbs[name]
		if !ok {
			t.Fatalf("the verb table lacks %s", name)
		}

		if v.cancelBudget != 60*time.Second || v.run == nil {
			t.Errorf("%s has the cancel budget %s, want 60s, and a run function", name, v.cancelBudget)
		}
	}

	if len(verbErrs) != 0 {
		t.Errorf("the table refused registrations: %v", verbErrs)
	}
}

func TestBOSHOperationCommands(t *testing.T) {
	t.Setenv(envBloc, "lab")

	const sha = "0123456789012345678901234567890123456789"

	cases := []struct {
		verb string
		env  map[string]string
		want string
	}{
		{"bosh.recreate", nil, "bosh --parent recreate -n"},
		{"bosh.recreate", map[string]string{envBOSHInstance: "router/0b6c1f3e-0a1d"}, "bosh --parent recreate -n --no-converge router/0b6c1f3e-0a1d"},
		{"bosh.recreate-fix", nil, "bosh --parent recreate -n --fix"},
		{"bosh.recreate-fix", map[string]string{envBOSHInstance: "router/0b6c1f3e-0a1d"}, "bosh --parent recreate -n --fix --no-converge router/0b6c1f3e-0a1d"},
		{"bosh.start", nil, "bosh --parent start -n"},
		{"bosh.start", map[string]string{envBOSHInstance: "router"}, "bosh --parent start -n router"},
		{"bosh.start", map[string]string{envBOSHInstance: "router/0b6c1f3e-0a1d"}, "bosh --parent start -n --no-converge router/0b6c1f3e-0a1d"},
		{"bosh.stop", nil, "bosh --parent stop -n"},
		{"bosh.stop", map[string]string{envBOSHStopHard: "false", envBOSHInstance: "router"}, "bosh --parent stop -n router"},
		{"bosh.stop", map[string]string{envBOSHStopHard: "true"}, "bosh --parent stop -n --hard"},
		{"bosh.stop", map[string]string{envBOSHStopHard: "true", envBOSHInstance: "router/0b6c1f3e-0a1d"}, "bosh --parent stop -n --hard --no-converge router/0b6c1f3e-0a1d"},
		{"bosh.restart", nil, "bosh --parent restart -n"},
		{"bosh.restart", map[string]string{envBOSHInstance: "router/0b6c1f3e-0a1d"}, "bosh --parent restart -n --no-converge router/0b6c1f3e-0a1d"},
		{"bosh.errand", map[string]string{envBOSHErrand: "smoke-tests"}, "bosh --parent run-errand -n smoke-tests"},
		{"bosh.cloudcheck", nil, "bosh --parent cloud-check --report"},
		{"bosh.cloudcheck-fix", nil, "bosh --parent cloud-check -n --auto"},
		{"bosh.cleanup", nil, "bosh --self clean-up -n"},
		{"bosh.cleanup", map[string]string{envBOSHCleanupAll: "true"}, "bosh --self clean-up -n --all"},
		{"bosh.resurrection", map[string]string{envBOSHResurrection: "off"}, "bosh --self update-resurrection -n off"},
		{"bosh.configs-upload", map[string]string{envBOSHConfigType: "runtime"}, "bosh-configs upload --type runtime -y"},
		{"bosh.upload-release", map[string]string{envBOSHUploadURL: "https://bosh.io/d/r?v=1"}, "bosh --self upload-release -n https://bosh.io/d/r?v=1"},
		{"bosh.upload-stemcell", map[string]string{envBOSHUploadURL: "https://bosh.io/d/s", envBOSHUploadSHA1: sha}, "bosh --self upload-stemcell -n --sha1=" + sha + " https://bosh.io/d/s"},
	}

	// Each verb runs in a process of its own, as a request runs it.
	for _, c := range cases {
		env := map[string]string{envGenesisEnv: "lab-mgmt", envBOSHDeployment: "lab-mgmt-cf"}
		maps.Copy(env, c.env)

		g := startGenesisVerb(t, c.verb, env, map[string][]string{"bosh": {"lab-mgmt"}, "cf": {"lab-mgmt"}})

		code, lines := g.wait(t)
		if code != 0 {
			t.Errorf("%s %v exited %d:\n%q", c.verb, c.env, code, lines)

			continue
		}

		if got := strings.Join(g.recorded(t, "args"), " "); got != "lab-mgmt "+c.want {
			t.Errorf("%s %v runs %q, want %q", c.verb, c.env, got, "lab-mgmt "+c.want)
		}
	}
}

func TestBOSHOperationRefusesValuesThatAreNotOnes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		verb string
		env  map[string]string
	}{
		{"bosh.recreate", map[string]string{envBOSHInstance: "--all"}},
		{"bosh.recreate", map[string]string{envBOSHInstance: "a b"}},
		{"bosh.recreate-fix", map[string]string{envBOSHInstance: "--all"}},
		{"bosh.cloudcheck-resolve", nil},
		{"bosh.cloudcheck-resolve", map[string]string{envBOSHResolutions: "--auto"}},
		{"bosh.start", map[string]string{envBOSHInstance: "--all"}},
		{"bosh.start", map[string]string{envBOSHInstance: "router/0;x"}},
		{"bosh.stop", map[string]string{envBOSHInstance: "--hard"}},
		{"bosh.stop", map[string]string{envBOSHStopHard: "--hard"}},
		{"bosh.stop", map[string]string{envBOSHStopHard: "TRUE"}},
		{"bosh.restart", map[string]string{envBOSHInstance: "--skip-drain"}},
		{"bosh.disk-delete", nil},
		{"bosh.disk-delete", map[string]string{envBOSHDisk: "--force"}},
		{"bosh.disk-delete", map[string]string{envBOSHDisk: "disk-1 disk-2"}},
		{"bosh.disk-delete", map[string]string{envBOSHDisk: strings.Repeat("d", 1025)}},
		{"bosh.disk-attach", nil},
		{"bosh.disk-attach", map[string]string{envBOSHDisk: "disk-1"}},
		{"bosh.disk-attach", map[string]string{envBOSHDisk: "disk-1", envBOSHInstance: "router"}},
		{"bosh.disk-attach", map[string]string{envBOSHDisk: "-d", envBOSHInstance: "router/0b6c1f3e"}},
		{"bosh.release-delete", nil},
		{"bosh.release-delete", map[string]string{envBOSHRelease: "cf"}},
		{"bosh.release-delete", map[string]string{envBOSHRelease: "cf/"}},
		{"bosh.release-delete", map[string]string{envBOSHRelease: "--force/1"}},
		{"bosh.release-delete", map[string]string{envBOSHRelease: "cf/--force"}},
		{"bosh.release-delete", map[string]string{envBOSHRelease: "cf/1/2"}},
		{"bosh.stemcell-delete", nil},
		{"bosh.stemcell-delete", map[string]string{envBOSHStemcell: "ubuntu"}},
		{"bosh.stemcell-delete", map[string]string{envBOSHStemcell: "-d/1.2"}},
		{"bosh.task-cancel", nil},
		{"bosh.task-cancel", map[string]string{envBOSHTask: "--all"}},
		{"bosh.errand", nil},
		{"bosh.errand", map[string]string{envBOSHErrand: "-x"}},
		{"bosh.cleanup", map[string]string{envBOSHCleanupAll: "yes"}},
		{"bosh.resurrection", nil},
		{"bosh.resurrection", map[string]string{envBOSHResurrection: "paused"}},
		{"bosh.configs-upload", nil},
		{"bosh.configs-upload", map[string]string{envBOSHConfigType: "network"}},
		{"bosh.upload-release", nil},
		{"bosh.upload-release", map[string]string{envBOSHUploadURL: "/etc/passwd"}},
		{"bosh.upload-release", map[string]string{envBOSHUploadURL: "http://example.com/r"}},
		{"bosh.upload-release", map[string]string{envBOSHUploadURL: "https://user:pass@example.com/r"}},
		{"bosh.upload-stemcell", map[string]string{envBOSHUploadURL: "https://example.com/s", envBOSHUploadSHA1: "abc"}},
	}

	for _, c := range cases {
		args, err := boshOps[c.verb](func(k string) string { return c.env[k] })
		if err == nil {
			t.Errorf("%s %v runs %q, want a refusal", c.verb, c.env, args)

			continue
		}

		for _, v := range c.env {
			if strings.Contains(err.Error(), v) {
				t.Errorf("%s: the refusal writes out the value it refused", c.verb)
			}
		}
	}
}

func TestBOSHOperationRefusesAnEnvironmentOrDeploymentThatIsNotTheBlocs(t *testing.T) {
	t.Setenv(envBloc, "lab")

	repos := map[string][]string{"bosh": {"lab-mgmt", "lab-b-mgmt"}, "cf": {"lab-mgmt"}}

	for _, c := range []struct{ verb, env, deployment string }{
		{"bosh.cleanup", "lab-b-mgmt", ""},
		{"bosh.recreate", "lab-mgmt", ""},
		{"bosh.recreate", "lab-mgmt", "lab-ocf-cf"},
		{"bosh.recreate", "lab-mgmt", "lab-mgmt-vault"},
	} {
		g := startGenesisVerb(t, c.verb, map[string]string{envGenesisEnv: c.env, envBOSHDeployment: c.deployment}, repos)

		if code, lines := g.wait(t); code == 0 {
			t.Errorf("%s of %s %s ran:\n%q", c.verb, c.env, c.deployment, lines)
		}
	}
}

func TestBOSHDeploymentKind(t *testing.T) {
	t.Parallel()

	kind, err := boshDeploymentKind("lab-mgmt", "lab-mgmt-cf")
	if err != nil || kind != "cf" {
		t.Errorf("the kind is %q, %v, want cf", kind, err)
	}

	for _, d := range []string{"", "lab-mgmt", "lab-mgmt-", "other-cf", "lab-mgmt--x"} {
		_, err = boshDeploymentKind("lab-mgmt", d)
		if err == nil {
			t.Errorf("%q names a deployment of lab-mgmt", d)
		}
	}
}
