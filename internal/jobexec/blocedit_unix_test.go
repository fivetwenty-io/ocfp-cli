//go:build unix

package jobexec

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

const editConfigFile = `# notes of the operator
blocs:
  ocfp-lab-y:
    name: ocfp-lab-y
    provider: pve
    api_endpoint: https://pve.example.test:8006/api2/json
    auth_token: tok-id-value
    token_secret: tok-secret-value
    nodes: [pve1]
    # who may reach the bastion
    allowed_ingress_ips:
      - 203.0.113.7/32
    network:
      cidr: 10.20.0.0/16
      dnsServers: [10.20.0.2]
    cloudflare:
      enabled: true
      zone: example.test # the public zone
      api_token: cf-token-value
    ingress:
    tailscale:
    artifacts:
      data:
      tls:
    fqdns:
      base: lab.example.test
      mgmt:
        shield: shield.lab.example.test
        grafana: grafana.lab.example.test
`

// editFake is the bloc config verbs against a config file of the test's own.
type editFake struct {
	s    blocConfigEdit
	file string
	env  map[string]string
}

func editFakeWith(t *testing.T, body string) *editFake {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("OCFP_CONFIG_PATH", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("HOME", dir)

	f := &editFake{file: filepath.Join(dir, "config.yml"), env: map[string]string{}}
	must(t, os.WriteFile(f.file, []byte(body), 0o600))

	f.s = blocConfigEdit{
		stateHome: filepath.Join(dir, "locks"),
		bloc:      func() (string, error) { return testBlocBloc, nil },
		source: func(bloc string) (string, error) {
			_, err := config.LoadBlocFromFile(f.file, bloc)

			return f.file, err
		},
		env: func(name string) string { return f.env[name] },
	}

	return f
}

func (f *editFake) read(t *testing.T) string {
	t.Helper()

	b, err := os.ReadFile(f.file)
	must(t, err)

	return string(b)
}

func (f *editFake) section(t *testing.T, id string) BlocSection {
	t.Helper()

	d, err := ReadBlocDefinition(f.file, testBlocBloc)
	must(t, err)

	s, ok := sectionOf(d, id)
	if !ok {
		t.Fatalf("no section %s in %+v", id, d)
	}

	return s
}

// set runs bloc-config.set with patch on the section as it is now.
func (f *editFake) set(t *testing.T, section, patch string) (int, mgmtRecords, string) {
	t.Helper()

	var fields map[string]any

	_ = json.Unmarshal([]byte(patch), &fields)

	f.env[envBlocConfigSection] = section
	f.env[envBlocConfigFields] = strings.Join(slices.Sorted(maps.Keys(fields)), ",")

	if f.env[envBlocConfigRevision] == "" {
		d, _ := ReadBlocDefinition(f.file, testBlocBloc)
		s, _ := sectionOf(d, section)
		f.env[envBlocConfigRevision] = s.Revision
	}

	defer delete(f.env, envBlocConfigRevision)

	j, buf := newTestJob(t)
	j.input = []byte(patch)

	code, err := f.s.set(t.Context(), j)
	must(t, err)

	return code, mgmtRecordsOf(t, buf), buf.String()
}

func (f *editFake) access(t *testing.T, section, name, before, after string) (int, mgmtRecords) {
	t.Helper()

	f.env = map[string]string{
		envBlocConfigSection: section, envBlocConfigFields: name, envBlocConfigRevision: f.section(t, section).Revision,
		envBlocConfigBefore: before, envBlocConfigAfter: after,
	}

	j, buf := newTestJob(t)

	code, err := f.s.setAccess(t.Context(), j)
	must(t, err)

	return code, mgmtRecordsOf(t, buf)
}

func TestBlocConfigVerbsAreRegistered(t *testing.T) {
	t.Parallel()

	if v := verbs["bloc-config.set"]; v.run == nil || v.input.max != maxVerbInput || v.input.code != blocenv.CodeBlocConfigInvalid {
		t.Errorf("bloc-config.set is %+v", v)
	}

	if v := verbs["bloc-config.set-access"]; v.run == nil || v.input.takes() {
		t.Errorf("bloc-config.set-access is %+v", v)
	}

	env := map[string]string{}
	for _, name := range blocConfigEnvNames() {
		env[name] = "x"
	}

	if got := passedEnv(env); len(got) != len(env) {
		t.Errorf("the verb process gets %q", got)
	}
}

func TestBlocConfigSetWritesOneSection(t *testing.T) {
	f := editFakeWith(t, editConfigFile)
	before := f.section(t, "ingress").Revision

	code, got, raw := f.set(t, "ingress", `{"zone":"new.example.test","tunnel_name":"edge-1","origin":"https://10.20.0.9"}`)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if want := stepsOf("render", "write"); !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q, want %q", got.steps(), want)
	}

	body := f.read(t)
	for _, want := range []string{"# notes of the operator", "zone: new.example.test # the public zone", "tunnel_name: edge-1", "api_token: cf-token-value", "# who may reach the bastion"} {
		if !strings.Contains(body, want) {
			t.Errorf("the file lacks %q:\n%s", want, body)
		}
	}

	// The records name the fields and the revisions, and never a value.
	after := f.section(t, "ingress").Revision
	for _, want := range []string{"tunnel_name", before, after} {
		if !strings.Contains(raw, want) {
			t.Errorf("the records lack %q: %s", want, raw)
		}
	}

	for _, value := range []string{"new.example.test", "edge-1", "10.20.0.9", "cf-token-value", "tok-secret-value"} {
		if strings.Contains(raw, value) {
			t.Errorf("the records hold %q: %s", value, raw)
		}
	}

	backups, err := filepath.Glob(filepath.Join(filepath.Dir(f.file), ".config.yml.backup-*"))
	must(t, err)

	if len(backups) != 1 {
		t.Fatalf("backups %q", backups)
	}

	if b, _ := os.ReadFile(backups[0]); string(b) != editConfigFile {
		t.Errorf("the backup holds %q", b)
	}
}

func TestBlocConfigSetWritesEverySection(t *testing.T) {
	f := editFakeWith(t, editConfigFile)

	for _, c := range []struct{ section, patch, key, want string }{
		{"network", `{"dns":["10.20.0.4","10.20.0.5"]}`, "dns", "10.20.0.4 10.20.0.5"},
		{"domains", `{"base":"y.example.test","mgmt":["shield=s.y.example.test","grafana="]}`, "mgmt", "shield=s.y.example.test"},
		{"artifacts", `{"enabled":"true","cpu":"4","disk_size_gib":"200","tls_mode":"self-signed"}`, "disk_size_gib", "200"},
		{"ingress", `{"tailscale_enabled":"false","apps_domain":""}`, "tailscale_enabled", "false"},
	} {
		code, got, _ := f.set(t, c.section, c.patch)
		if code != 0 {
			t.Errorf("%s: exit code %d: %q", c.section, code, got.logs)

			continue
		}

		s := f.section(t, c.section)
		i := slices.IndexFunc(s.Fields, func(b BlocField) bool { return b.Key == c.key })

		if i < 0 || s.Fields[i].Value+strings.Join(s.Fields[i].List, " ") != c.want {
			t.Errorf("%s holds %+v, want %s = %s", c.section, s.Fields, c.key, c.want)
		}
	}

	if body := f.read(t); strings.Contains(body, "\n      dns:") || !strings.Contains(body, "dnsServers") {
		t.Errorf("the servers are not under the name the file gave them:\n%s", body)
	}
}

func TestBlocConfigSetRefusesAStaleRevision(t *testing.T) {
	f := editFakeWith(t, editConfigFile)
	f.env[envBlocConfigRevision] = "0000000000000000"

	code, got, _ := f.set(t, "ingress", `{"zone":"new.example.test"}`)
	wantRefused(t, code, got, blocConfigStepWrite, blocenv.CodeBlocConfigChanged)
	wantUntouched(t, f)
}

func wantUntouched(t *testing.T, f *editFake) {
	t.Helper()

	if f.read(t) != editConfigFile {
		t.Error("a refused edit changed the file")
	}

	left, err := filepath.Glob(filepath.Join(filepath.Dir(f.file), ".config*"))
	must(t, err)

	if len(left) != 0 {
		t.Errorf("a refused edit left %q", left)
	}
}

func TestBlocConfigSetRefusesWhatItDoesNotEdit(t *testing.T) {
	f := editFakeWith(t, editConfigFile)

	for _, c := range []struct{ section, patch, code string }{
		{"provider", `{"token_secret":"zz-value"}`, blocenv.CodeBlocConfigFieldRefused},
		{"bastion", `{"flavor":"zz-value"}`, blocenv.CodeBlocConfigFieldRefused},
		{"zones", `{"azs":["zz-value"]}`, blocenv.CodeBlocConfigFieldRefused},
		{"ingress", `{"api_token":"zz-value"}`, blocenv.CodeBlocConfigFieldRefused},
		{"ingress", `{"api_token_vault_path":"zz-value"}`, blocenv.CodeBlocConfigFieldRefused},
		{"ingress", `{"allowed_ingress_ips":["0.0.0.0/0"]}`, blocenv.CodeBlocConfigFieldRefused},
		{"network", `{"egress_ranges":["198.51.100.0/24"]}`, blocenv.CodeBlocConfigFieldRefused},
		{"network", `{"cidr":"10.0.0.0/8"}`, blocenv.CodeBlocConfigFieldRefused},
		{"ingress", `{"zone":"zz value"}`, blocenv.CodeBlocConfigInvalid},
		{"ingress", `{"zone":["zz-value"]}`, blocenv.CodeBlocConfigInvalid},
		{"ingress", `{"zone":7}`, blocenv.CodeBlocConfigInvalid},
		{"ingress", `{"zone":null}`, blocenv.CodeBlocConfigInvalid},
		{"ingress", `{}`, blocenv.CodeBlocConfigInvalid},
		{"ingress", `zz-value`, blocenv.CodeBlocConfigInvalid},
		{"ingress", `{"origin":"https://u:zz-value@10.0.0.1"}`, blocenv.CodeBlocConfigInvalid},
		{"ingress", `{"cloudflare_enabled":"zz-value"}`, blocenv.CodeBlocConfigInvalid},
		{"network", `{"dns":["zz-value"]}`, blocenv.CodeBlocConfigInvalid},
		{"network", `{"dns":["10.0.0.1","10.0.0.1"]}`, blocenv.CodeBlocConfigInvalid},
		{"domains", `{"mgmt":["zz-value"]}`, blocenv.CodeBlocConfigInvalid},
		{"artifacts", `{"cpu":"-1"}`, blocenv.CodeBlocConfigInvalid},
	} {
		code, got, raw := f.set(t, c.section, c.patch)
		wantRefused(t, code, got, blocStepRender, c.code)

		if strings.Contains(raw, "zz-value") {
			t.Errorf("%s %s: the records hold the value: %s", c.section, c.patch, raw)
		}
	}

	wantUntouched(t, f)
}

// The names in the env are what the job's record shows, so they must be the
// names the patch changes.
func TestBlocConfigSetRefusesFieldsTheEnvDoesNotName(t *testing.T) {
	f := editFakeWith(t, editConfigFile)
	f.env = map[string]string{envBlocConfigSection: "ingress", envBlocConfigRevision: f.section(t, "ingress").Revision, envBlocConfigFields: "zone"}

	j, buf := newTestJob(t)
	j.input = []byte(`{"zone":"new.example.test","tunnel_name":"edge-1"}`)

	code, err := f.s.set(t.Context(), j)
	must(t, err)
	wantRefused(t, code, mgmtRecordsOf(t, buf), blocStepRender, blocenv.CodeBlocConfigInvalid)
	wantUntouched(t, f)
}

func TestBlocConfigSetRefusesAConfigThatDoesNotLoad(t *testing.T) {
	f := editFakeWith(t, editConfigFile)

	code, got, _ := f.set(t, "ingress", `{"cloudflare_enabled":"false","provider":"cloudflared"}`)
	wantRefused(t, code, got, blocConfigStepWrite, blocenv.CodeBlocConfigInvalid)
	wantUntouched(t, f)
}

// An edit that cannot be spliced says why and writes nothing. It never
// renders the file again to make room.
func TestBlocConfigSetNamesWhyItCannotEditTheFile(t *testing.T) {
	for reason, body := range map[string]string{
		"has no artifacts block": strings.Replace(editConfigFile, "    artifacts:\n      data:\n      tls:\n", "", 1),
		"flow map":               strings.Replace(editConfigFile, "    artifacts:\n      data:\n      tls:\n", "    artifacts: {cpu: 2}\n", 1),
	} {
		f := editFakeWith(t, body)

		code, got, raw := f.set(t, "artifacts", `{"cpu":"4"}`)
		wantRefused(t, code, got, blocConfigStepWrite, blocenv.CodeBlocConfigWriteFailed)

		if !strings.Contains(raw, reason) || f.read(t) != body {
			t.Errorf("%s: the records are %s and the file %q", reason, raw, f.read(t))
		}
	}
}

func TestBlocConfigSetRefusesWhileAnotherEditRuns(t *testing.T) {
	f := editFakeWith(t, editConfigFile)

	dir := filepath.Join(f.s.stateHome, blocConfigState)
	must(t, os.MkdirAll(dir, 0o700))

	held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)
	must(t, lockOut(held))

	code, got, _ := f.set(t, "ingress", `{"zone":"new.example.test"}`)
	wantRefused(t, code, got, blocConfigStepWrite, blocenv.CodeBlocConfigBusy)
	wantUntouched(t, f)

	unlockClose(held)
}

func TestBlocConfigSetAccessRecordsTheRangesItChanges(t *testing.T) {
	f := editFakeWith(t, editConfigFile)

	code, got := f.access(t, "ingress", "allowed_ingress_ips", "203.0.113.7/32", "203.0.113.7/32,0.0.0.0/0")
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if want := []string{"203.0.113.7/32", "0.0.0.0/0"}; !slices.Equal(listOf(f.section(t, "ingress"), "allowed_ingress_ips"), want) {
		t.Errorf("the section holds %+v", f.section(t, "ingress"))
	}

	if !slices.ContainsFunc(got.logs, func(l string) bool {
		return strings.Contains(l, `"ranges_before":["203.0.113.7/32"],"ranges_after":["203.0.113.7/32","0.0.0.0/0"]`)
	}) {
		t.Errorf("the log does not say what changed: %q", got.logs)
	}

	code, got = f.access(t, "network", "egress_ranges", noRanges, "198.51.100.0/24")
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	code, got = f.access(t, "network", "egress_ranges", "198.51.100.0/24", noRanges)
	if code != 0 || len(listOf(f.section(t, "network"), "egress_ranges")) != 0 {
		t.Errorf("exit code %d, section %+v: %q", code, f.section(t, "network"), got.logs)
	}
}

func TestBlocConfigSetAccessRefuses(t *testing.T) {
	f := editFakeWith(t, editConfigFile)
	was := "203.0.113.7/32"

	for _, c := range []struct{ section, name, before, after, step, code string }{
		{"ingress", "zone", was, was, blocStepRender, blocenv.CodeBlocConfigFieldRefused},
		{"network", "allowed_ingress_ips", was, was, blocStepRender, blocenv.CodeBlocConfigFieldRefused},
		{"ingress", "allowed_ingress_ips", was, "", blocStepRender, blocenv.CodeBlocConfigInvalid},
		{"ingress", "allowed_ingress_ips", was, "office", blocStepRender, blocenv.CodeBlocConfigInvalid},
		{"ingress", "allowed_ingress_ips", was, "203.0.113.9/24", blocStepRender, blocenv.CodeBlocConfigInvalid},
		{"ingress", "allowed_ingress_ips", was, "2001:db8::1", blocStepRender, blocenv.CodeBlocConfigInvalid},
		{"network", "egress_ranges", noRanges, "0.0.0.0/0", blocStepRender, blocenv.CodeBlocConfigInvalid},
		{"ingress", "allowed_ingress_ips", "203.0.113.8/32", "198.51.100.0/24", blocConfigStepWrite, blocenv.CodeBlocConfigChanged},
	} {
		code, got := f.access(t, c.section, c.name, c.before, c.after)
		wantRefused(t, code, got, c.step, c.code)
	}

	wantUntouched(t, f)
}

func TestBlocConfigSetRefusesABlocItCannotLoad(t *testing.T) {
	f := editFakeWith(t, strings.Replace(editConfigFile, "cidr: 10.20.0.0/16", "cidr: [", 1))
	f.env[envBlocConfigRevision] = "x"

	code, got, raw := f.set(t, "ingress", `{"zone":"new.example.test"}`)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeBlocConfigUnreadable)

	if bytes.Contains([]byte(raw), []byte("tok-")) {
		t.Errorf("the refusal quotes the file: %s", raw)
	}
}
