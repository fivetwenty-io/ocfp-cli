//go:build unix

package jobexec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

			calls := f.calls(t)

			upload, secrets, deploy := slices.Index(calls, cfDNSAliasesUpload), slices.Index(calls, "add-secrets"), slices.Index(calls, "deploy --yes --redact")
			if upload < 0 || secrets < upload || deploy < upload {
				t.Errorf("genesis calls %q upload the runtime config after the deploy", calls)
			}

			msg := got.finished(blocStepDNSAliases).Message
			if !strings.Contains(msg, "now holds runtime config "+blocenv.DNSAliasesConfig) || !strings.Contains(msg, strings.Join(rc.Domains, ", ")) {
				t.Errorf("dns-aliases finished %q", msg)
			}
		})
	}
}

// A director that holds the config as rendered is left alone, and one that
// holds another version of it gets the render.
func TestCFUploadsTheDNSAliasesOnlyWhenTheyDiffer(t *testing.T) {
	t.Parallel()

	f := cfFakeWith(t)
	f.cfDeployed(t, true)
	heldConfig(t, f.write, string(cfAliases(t, f).Body))

	code, got := runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	calls := f.calls(t)
	if !slices.Contains(calls, cfDNSAliasesRead) || slices.Contains(calls, cfDNSAliasesUpload) {
		t.Errorf("genesis calls %q, want a read and no upload", calls)
	}

	if msg := got.finished(blocStepDNSAliases).Message; !strings.Contains(msg, "already holds runtime config "+blocenv.DNSAliasesConfig) {
		t.Errorf("dns-aliases finished %q", msg)
	}

	f = cfFakeWith(t)
	f.cfDeployed(t, true)
	heldConfig(t, f.write, "addons: []\n")

	code, got = runCF(t, f, verbCFUpdate)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if calls := f.calls(t); !slices.Contains(calls, cfDNSAliasesUpload) {
		t.Errorf("genesis calls %q upload no changed config", calls)
	}

	if msg := got.finished(blocStepDNSAliases).Message; !strings.Contains(msg, "holds the changed runtime config") {
		t.Errorf("dns-aliases finished %q", msg)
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
		if strings.Contains(c, "configs") || strings.Contains(c, "update-config") {
			t.Errorf("the mgmt tier touched its director's configs: %q", c)
		}
	}
}

// A rerun against a director that already holds the config writes nothing.
func TestServicesOCFLeavesMatchingDNSAliasesAlone(t *testing.T) {
	t.Parallel()

	f := servicesFakeWith(t)
	f.cfReady(t)
	heldConfig(t, f.write, string(svcAliases(t, f).Body))

	code, got := runServices(t, f, servicesOCFTier)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	calls := f.lines(t, "calls")
	if !slices.Contains(calls, "blacksmith "+cfDNSAliasesRead) || slices.Contains(calls, "blacksmith "+cfDNSAliasesUpload) {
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
