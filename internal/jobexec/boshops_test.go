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
	"bosh.recreate": boshRecreateArgs, "bosh.errand": boshErrandArgs,
	"bosh.cloudcheck": boshCloudCheckArgs, "bosh.cloudcheck-fix": boshCloudCheckFixArgs,
	"bosh.cleanup": boshCleanupArgs, "bosh.resurrection": boshResurrectionArgs,
	"bosh.configs-upload": boshConfigsUploadArgs, "bosh.upload-release": boshUploadReleaseArgs,
	"bosh.upload-stemcell": boshUploadStemcellArgs,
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
	t.Parallel()

	const sha = "0123456789012345678901234567890123456789"

	cases := []struct {
		verb string
		env  map[string]string
		want string
	}{
		{"bosh.recreate", nil, "bosh --parent recreate -n"},
		{"bosh.recreate", map[string]string{envBOSHInstance: "router/0b6c1f3e-0a1d"}, "bosh --parent recreate -n router/0b6c1f3e-0a1d"},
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
		env := map[string]string{envGenesisEnv: "lab-a"}
		maps.Copy(env, c.env)

		g := startGenesisVerb(t, c.verb, env, map[string][]string{"cf": {"lab-a"}})

		code, lines := g.wait(t)
		if code != 0 {
			t.Errorf("%s %v exited %d:\n%q", c.verb, c.env, code, lines)

			continue
		}

		if got := strings.Join(g.recorded(t, "args"), " "); got != "lab-a "+c.want {
			t.Errorf("%s %v runs %q, want %q", c.verb, c.env, got, "lab-a "+c.want)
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
