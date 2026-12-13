//go:build unix

package jobexec

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
)

// heldConfig makes a fake director hold the runtime config of DNS aliases
// with content, beside the configs every director holds.
func heldConfig(t *testing.T, write func(*testing.T, string, string), content string) {
	t.Helper()

	row, err := json.Marshal(map[string]any{"id": "7", "type": "runtime", "name": blocenv.DNSAliasesConfig, "content": content})
	if err != nil {
		t.Fatal(err)
	}

	write(t, "configs.json", rows(`{"type":"cloud","name":"default"}`, `{"type":"cpi","name":"default"}`,
		`{"type":"runtime","name":"dns","id":"3*"}`, `{"type":"runtime","name":"`+blocenv.DNSAliasesConfig+`","id":"7*"}`))
	write(t, "config.json", rows(string(row)))
}

// heldRelease makes a fake director hold the release of the aliases job at
// version, beside a release every director holds.
func heldRelease(t *testing.T, write func(*testing.T, string, string), name, version string) {
	t.Helper()

	write(t, "releases.json", rows(`{"name":"bosh-dns-aliases","version":"0.0.4*"}`, `{"name":"`+name+`","version":"`+version+`","commit_hash":"7a8f9513"}`))
}

// reserialized is body as the director returns it: the same YAML, written
// again from its parsed form, with its keys sorted and a document marker.
func reserialized(t *testing.T, body []byte) string {
	t.Helper()

	var doc any

	err := yaml.Unmarshal(body, &doc)
	if err != nil {
		t.Fatal(err)
	}

	out, err := yaml.MarshalWithOptions(doc, yaml.Indent(4))
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(out), string(body)) {
		t.Fatal("the reserialized config reads as the render")
	}

	return "---\n" + string(out)
}

// cfAliases is the runtime config that the CF fake's vault renders.
func cfAliases(t *testing.T, f *cfFake) blocenv.RenderedDNSAliases {
	t.Helper()

	in, err := f.d.inputs(testBlocBloc)
	if err != nil {
		t.Fatal(err)
	}

	rc, err := blocenv.RenderOCFDNSAliases(in, blocenv.CodeCFConfigMissing)
	if err != nil {
		t.Fatal(err)
	}

	return rc
}

// The OCF director gets the runtime config before CF deploys, so that CF's
// deploy and every later deploy on the director carry the aliases.
func TestCFGivesTheDirectorItsDNSAliasesBeforeTheDeploy(t *testing.T) {
	t.Parallel()

	for _, verb := range []string{verbCFCreate, verbCFUpdate} {
		t.Run(verb, func(t *testing.T) {
			t.Parallel()

			f := cfFakeWith(t)
			if verb == verbCFUpdate {
				f.cfDeployed(t, true)
			}

			code, got := runCF(t, f, verb)
			if code != 0 {
				t.Fatalf("exit code %d: %q", code, got.logs)
			}

			rc := cfAliases(t, f)

			uploaded, err := os.ReadFile(filepath.Join(f.out, "update-config.yml"))
			if err != nil {
				t.Fatal(err)
			}

			if string(uploaded) != string(rc.Body) {
				t.Errorf("uploaded\n%s\nwant\n%s", uploaded, rc.Body)
			}

			release, err := os.ReadFile(filepath.Join(f.out, "upload-release.tgz"))
			if err != nil || !bytes.Equal(release, rc.Release.Tarball) {
				t.Errorf("the director did not get the aliases job's release: %v", err)
			}

			calls := f.calls(t)

			rel, upload := slices.Index(calls, cfDNSAliasesUploadRelease), slices.Index(calls, cfDNSAliasesUpload)
			secrets, deploy := slices.Index(calls, "add-secrets"), slices.Index(calls, "deploy --yes --redact")

			if rel < 0 || upload < rel || secrets < upload || deploy < upload {
				t.Errorf("genesis calls %q do not upload the release, then the runtime config, before the deploy", calls)
			}

			msg := got.finished(blocStepDNSAliases).Message
			if !strings.Contains(msg, "now holds runtime config "+blocenv.DNSAliasesConfig) || !strings.Contains(msg, strings.Join(rc.Domains, ", ")) ||
				!strings.Contains(msg, "release "+rc.Release.Name+"/"+rc.Release.Version) {
				t.Errorf("dns-aliases finished %q", msg)
			}
		})
	}
}

// A director that holds the config as rendered is left alone, though it
// writes the config back in its own form, and one that holds another
// version of it gets the render. A director that holds the release's
// version is not given it again, and one that holds another version is.
func TestCFUploadsTheDNSAliasesOnlyWhenTheyDiffer(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)
	rc := cfAliases(t, f)
	heldConfig(t, f.write, reserialized(t, rc.Body))
	heldRelease(t, f.write, rc.Release.Name, rc.Release.Version+"*")

	code, got := runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	calls := f.calls(t)
	if !slices.Contains(calls, cfDNSAliasesRead) || slices.Contains(calls, cfDNSAliasesUpload) || slices.Contains(calls, cfDNSAliasesUploadRelease) {
		t.Errorf("genesis calls %q, want a read and no upload", calls)
	}

	if msg := got.finished(blocStepDNSAliases).Message; strings.Contains(msg, "release") {
		t.Errorf("dns-aliases finished %q, which names a release it did not upload", msg)
	}

	if msg := got.finished(blocStepDNSAliases).Message; !strings.Contains(msg, "already holds runtime config "+blocenv.DNSAliasesConfig) {
		t.Errorf("dns-aliases finished %q", msg)
	}

	f = cfFakeWith(t)
	f.cfDeployed(t, true)
	heldConfig(t, f.write, "addons: []\n")
	heldRelease(t, f.write, rc.Release.Name, "0")

	code, got = runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if calls := f.calls(t); !slices.Contains(calls, cfDNSAliasesUpload) || !slices.Contains(calls, cfDNSAliasesUploadRelease) {
		t.Errorf("genesis calls %q upload no changed config or release", calls)
	}

	if msg := got.finished(blocStepDNSAliases).Message; !strings.Contains(msg, "holds the changed runtime config") {
		t.Errorf("dns-aliases finished %q", msg)
	}
}

// A held copy that is not YAML is not the render, so the director gets the
// render again.
func TestCFUploadsOverAConfigThatIsNotYAML(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)
	heldConfig(t, f.write, "addons: [\n")

	code, got := runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if calls := f.calls(t); !slices.Contains(calls, cfDNSAliasesUpload) {
		t.Errorf("genesis calls %q upload no config", calls)
	}
}

// A director whose config cannot be read stops the run before the deploy.
func TestCFRefusesWhenTheDNSAliasesCannotBeRead(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	heldConfig(t, f.write, "addons: []\n")
	f.write(t, "fail-config", "")

	code, got := runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepDNSAliases, blocenv.CodeCFDNSAliasesFailed)

	if calls := f.calls(t); slices.Contains(calls, "deploy --yes --redact") || slices.Contains(calls, cfDNSAliasesUpload) {
		t.Errorf("genesis calls %q after a failed read", calls)
	}

	f = cfFakeWith(t)
	f.write(t, "fail-upload-release", "")

	code, got = runCF(t, f, verbCFCreate)
	wantRefused(t, code, got, blocStepDNSAliases, blocenv.CodeCFDNSAliasesFailed)

	if calls := f.calls(t); slices.Contains(calls, cfDNSAliasesList) || slices.Contains(calls, cfDNSAliasesUpload) {
		t.Errorf("genesis calls %q give the director a config whose release it lacks", calls)
	}
}

// svcAliases is the runtime config that the services fake's vault renders.
func svcAliases(t *testing.T, f *servicesFake) blocenv.RenderedDNSAliases {
	t.Helper()

	in, err := f.s.inputs(testBlocBloc)
	if err != nil {
		t.Fatal(err)
	}

	rc, err := blocenv.RenderOCFDNSAliases(in.Inputs, blocenv.CodeServicesConfigMissing)
	if err != nil {
		t.Fatal(err)
	}

	return rc
}

// The ocf tier gives the OCF director the config before its first deploy,
// and the mgmt tier, whose director CF is not on, leaves its director's
// runtime configs alone.
func TestServicesOCFGivesTheDirectorItsDNSAliasesFirst(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)

	code, got := runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	uploaded, err := os.ReadFile(filepath.Join(f.out, "update-config.yml"))
	if err != nil {
		t.Fatal(err)
	}

	if want := svcAliases(t, f).Body; string(uploaded) != string(want) {
		t.Errorf("uploaded\n%s\nwant\n%s", uploaded, want)
	}

	f = servicesFakeWith(t)

	code, got = runServices(t, f, servicesMgmtTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if slices.Contains(got.steps(), "step_started "+blocStepDNSAliases) {
		t.Error("the mgmt tier ran the dns-aliases step")
	}

	for _, c := range f.lines(t, "calls") {
		if strings.Contains(c, "configs") || strings.Contains(c, "update-config") || strings.Contains(c, "release") {
			t.Errorf("the mgmt tier touched its director's configs: %q", c)
		}
	}
}

// A rerun against a director that already holds the config writes nothing.
func TestServicesOCFLeavesMatchingDNSAliasesAlone(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)
	rc := svcAliases(t, f)
	heldConfig(t, f.write, reserialized(t, rc.Body))
	heldRelease(t, f.write, rc.Release.Name, rc.Release.Version)

	code, got := runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	calls := f.lines(t, "calls")
	if !slices.Contains(calls, "blacksmith "+cfDNSAliasesRead) || slices.Contains(calls, "blacksmith "+cfDNSAliasesUpload) ||
		slices.Contains(calls, "blacksmith "+cfDNSAliasesUploadRelease) {
		t.Errorf("genesis calls %q, want a read and no upload", calls)
	}
}

// A failed upload stops the tier before any service deploys, and a vault
// that lacks an aliased domain stops it at the render.
func TestServicesOCFStopsAtTheDNSAliases(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)
	f.write(t, "fail-blacksmith-update-config", "")

	code, got := runServices(t, f, servicesOCFTier)
	wantRefused(t, code, got, blocStepDNSAliases, blocenv.CodeServicesDNSAliasesFailed)

	if deploys := deploysOf(f.lines(t, "calls")); len(deploys) != 0 {
		t.Errorf("deploys %q after a failed upload", deploys)
	}

	f = servicesFakeWith(t)
	f.cfReady(t)
	f.v.set("ocf/fqdns", map[string]any{"blacksmith": "blacksmith.y.example.org", "system": "system.y.example.org"})

	code, got = runServices(t, f, servicesOCFTier)
	wantRefused(t, code, got, blocStepRender, blocenv.CodeServicesConfigMissing)
}
