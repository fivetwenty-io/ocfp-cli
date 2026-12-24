package jobexec_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

// secrets are the values the fixture holds that no answer may carry.
var secrets = []string{"tok-id-value", "tok-secret-value", "cf-token-value", "git-pass-value", "PRIVATE-KEY-VALUE", "user-data-value"}

const definitionFixture = `blocs:
  lab:
    name: lab
    provider: pve
    region: dc1
    api_endpoint: https://admin:git-pass-value@pve.example.test:8006/api2/json
    auth_token: tok-id-value
    token_secret: tok-secret-value
    nodes: [pve1, pve2]
    network:
      cidr: 10.20.0.0/16
      availableIpStart: 10.20.1.1
      availableIpEnd: 10.20.1.200
      dns: [10.20.0.2]
    azs:
      z2: {zone: pve2}
      z1: {zone: pve1}
    bastion:
      flavor: bastion
      image: ubuntu
      userData: user-data-value
    cloudflare:
      enabled: true
      zone: example.test
      api_token: cf-token-value
    ingress:
      provider: cloudflared
    fqdns:
      base: lab.example.test
    deployments:
      url: https://x:git-pass-value@git.example.test/org/deployments.git
    keys:
      lab: PRIVATE-KEY-VALUE
`

func writeConfig(t *testing.T, body string) string {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("OCFP_CONFIG_PATH", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("HOME", dir)

	path := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func section(t *testing.T, d jobexec.BlocDefinition, id string) jobexec.BlocSection {
	t.Helper()

	for _, s := range d.Sections {
		if s.ID == id {
			return s
		}
	}

	t.Fatalf("no section %s in %+v", id, d.Sections)

	return jobexec.BlocSection{}
}

func field(s jobexec.BlocSection, key string) (jobexec.BlocField, bool) {
	for _, f := range s.Fields {
		if f.Key == key {
			return f, true
		}
	}

	return jobexec.BlocField{}, false
}

func TestReadBlocDefinitionShowsSectionsWithoutSecrets(t *testing.T) {
	path := writeConfig(t, definitionFixture)

	d, err := jobexec.ReadBlocDefinition(path, "lab")
	if err != nil {
		t.Fatal(err)
	}

	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range secrets {
		if strings.Contains(string(b), s) {
			t.Errorf("the definition carries %q", s)
		}
	}

	if !d.Valid || len(d.Problems) != 0 {
		t.Fatalf("valid %v, problems %+v", d.Valid, d.Problems)
	}

	var ids []string
	for _, s := range d.Sections {
		ids = append(ids, s.ID)
	}

	want := "provider,network,zones,bastion,ingress,domains,artifacts,deployments"
	if got := strings.Join(ids, ","); got != want {
		t.Fatalf("sections %s, want %s", got, want)
	}

	if f, ok := field(section(t, d, "provider"), "token_secret"); !ok || !f.Secret || !f.Present || f.Value != "" {
		t.Errorf("token_secret = %+v", f)
	}

	if f, _ := field(section(t, d, "provider"), "api_endpoint"); f.Value != "https://pve.example.test:8006/api2/json" {
		t.Errorf("api_endpoint = %q", f.Value)
	}

	if f, _ := field(section(t, d, "zones"), "azs"); strings.Join(f.List, " ") != "z1=pve1 z2=pve2" {
		t.Errorf("azs = %v", f.List)
	}

	if s := section(t, d, "network"); len(s.Revision) != 16 {
		t.Errorf("revision %q", s.Revision)
	}
}

func TestReadBlocDefinitionRevisionFollowsItsSection(t *testing.T) {
	path := writeConfig(t, definitionFixture)

	before, err := jobexec.ReadBlocDefinition(path, "lab")
	if err != nil {
		t.Fatal(err)
	}

	path = writeConfig(t, strings.Replace(definitionFixture, "base: lab.example.test", "base: other.example.test", 1))

	after, err := jobexec.ReadBlocDefinition(path, "lab")
	if err != nil {
		t.Fatal(err)
	}

	if section(t, before, "domains").Revision == section(t, after, "domains").Revision {
		t.Error("the domains revision did not change")
	}

	if section(t, before, "network").Revision != section(t, after, "network").Revision {
		t.Error("the network revision changed")
	}
}

func TestReadBlocDefinitionReportsProblems(t *testing.T) {
	cases := map[string]struct {
		body    string
		section string
		code    string
	}{
		"address range outside the network": {
			body:    strings.Replace(definitionFixture, "availableIpEnd: 10.20.1.200", "availableIpEnd: 10.99.1.200", 1),
			section: "network", code: "RANGE_OUTSIDE_NETWORK",
		},
		"range reversed": {
			body:    strings.Replace(definitionFixture, "availableIpStart: 10.20.1.1", "availableIpStart: 10.20.2.1", 1),
			section: "network", code: "RANGE_REVERSED",
		},
		"network unreadable": {
			body:    strings.Replace(definitionFixture, "cidr: 10.20.0.0/16", "cidr: ten", 1),
			section: "network", code: "CIDR_INVALID",
		},
		"no nodes": {
			body:    strings.Replace(definitionFixture, "nodes: [pve1, pve2]", "nodes: []", 1),
			section: "provider", code: "NODES_MISSING",
		},
		"loader refuses": {
			body:    strings.Replace(definitionFixture, "provider: cloudflared", "provider: carrier-pigeon", 1),
			section: "", code: "CONFIG_REFUSED",
		},
		"not yaml": {
			body:    "blocs:\n  lab:\n    token_secret: tok-secret-value\n  bad: [\n",
			section: "", code: "CONFIG_UNREADABLE",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, tc.body)

			d, err := jobexec.ReadBlocDefinition(path, "lab")
			if err != nil {
				t.Fatal(err)
			}

			if d.Valid {
				t.Fatal("valid")
			}

			found := false

			for _, p := range d.Problems {
				found = found || (p.Code == tc.code && p.Section == tc.section)

				for _, s := range secrets {
					if strings.Contains(p.Message, s) {
						t.Errorf("a problem carries %q", s)
					}
				}
			}

			if !found {
				t.Errorf("problems %+v, want %s in %q", d.Problems, tc.code, tc.section)
			}
		})
	}
}

func TestReadBlocDefinitionRefusesAnUnknownBloc(t *testing.T) {
	path := writeConfig(t, definitionFixture)

	if _, err := jobexec.ReadBlocDefinition(path, "other"); err == nil {
		t.Fatal("no error")
	}
}
