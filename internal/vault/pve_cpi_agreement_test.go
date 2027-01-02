package vault_test

import (
	"fmt"
	"testing"

	"github.com/goccy/go-yaml"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// recordSafe is a vault of maps, for the populate and the renders alike.
type recordSafe struct {
	vault.SafeInterface

	paths map[string]map[string]any
}

func (s *recordSafe) GetAll(p string) (map[string]any, error) {
	if data, ok := s.paths[p]; ok {
		return data, nil
	}

	return nil, vault.ErrNoSecretFoundAtPath(p)
}

func (s *recordSafe) SetMultiple(p string, data map[string]any) error {
	s.paths[p] = data

	return nil
}

// The renders take pve_verify_ssl from the record alone, so a director always
// does what the record says.
func TestTheRecordAndTheRendersAgreeOnVerifying(t *testing.T) {
	t.Parallel()

	const bloc = "ocfp-pve-lab-x"

	pools := func(pvepool.Conn, string) ([]pvepool.Pool, error) {
		return []pvepool.Pool{{Name: "local", Type: "dir", Content: []string{"import"}, Active: true, Enabled: true}}, nil
	}

	for _, verify := range []bool{false, true} {
		for _, file := range []string{"", "/etc/pve-ca.pem"} {
			for _, before := range []string{"", "false", "true"} {
				name := fmt.Sprintf("verify_ssl %v, api_ca_file %q, record %q", verify, file, before)

				safe := &recordSafe{paths: map[string]map[string]any{}}

				for _, env := range []string{"mgmt", "ocf"} {
					base := "secret/config/" + bloc + "/" + env
					subnet := base + "/net/subnets/" + map[string]string{"mgmt": "infra", "ocf": "ocfp-0"}[env]
					safe.paths[subnet] = map[string]any{"gateway": "10.1.16.1", "cidr_block": "10.1.16.0/20", "dns": "10.1.16.1"}
					safe.paths[subnet+"/reserved-ips"] = map[string]any{"bosh_ip": "10.1.20.64"}

					if before != "" {
						safe.paths[base+"/cpi/pve"] = map[string]any{"verify_ssl": before}
					}

					p := vault.NewPVEVaultProvider(&config.Config{
						Name: bloc, Provider: "pve", APIEndpoint: "https://pve.example.test:8006", Region: "pve-0",
						AuthToken: "ocfp@pve!cpi", TokenSecret: "s", StemcellStorage: "local", VerifySSL: verify, APICAFile: file,
					}, safe, bloc)

					if err := p.ConfigureCPI(env); err != nil {
						t.Fatalf("%s: populate %s: %v", name, env, err)
					}
				}

				mgmt, err := mgmtenv.Render(mgmtenv.Inputs{Bloc: bloc, Kit: "bosh", Vault: safe, Pins: mgmtenv.PVEPins(), Pools: pools})
				if err != nil {
					t.Fatalf("%s: render mgmt: %v", name, err)
				}

				ocf, err := blocenv.RenderOCF(blocenv.Inputs{Bloc: bloc, Kit: "dev", Repo: "bosh", Vault: safe, Pins: mgmtenv.PVEPins(), Pools: pools})
				if err != nil {
					t.Fatalf("%s: render ocf: %v", name, err)
				}

				for env, body := range map[string][]byte{"mgmt": mgmt.Body, "ocf": ocf.Body} {
					record := safe.paths["secret/config/"+bloc+"/"+env+"/cpi/pve"]["verify_ssl"]
					if got := verifyParam(t, body); got != record {
						t.Errorf("%s: %s: the render says %v and the record %v", name, env, got, record)
					}
				}
			}
		}
	}
}

// verifyParam is the pve_verify_ssl of a rendered env file, as the record
// would spell it.
func verifyParam(t *testing.T, body []byte) any {
	t.Helper()

	var doc struct {
		Configs struct {
			CPI map[string]any `yaml:"cpi"`
		} `yaml:"bosh-configs"`
	}

	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}

	return fmt.Sprint(doc.Configs.CPI["pve_verify_ssl"])
}
