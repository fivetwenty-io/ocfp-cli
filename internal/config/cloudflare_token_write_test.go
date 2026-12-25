package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/goccy/go-yaml"
)

// tokenPathOf reads cloudflare.api_token_vault_path and cloudflare.zone of
// the named bloc, which a blocs: map or a flat file holds, straight from
// the file.
func tokenPathOf(t *testing.T, p, bloc string) (string, string) {
	t.Helper()

	data, err := os.ReadFile(p) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	type cf struct {
		Path string `yaml:"api_token_vault_path"`
		Zone string `yaml:"zone"`
	}

	var doc struct {
		Blocs map[string]struct {
			Cloudflare cf `yaml:"cloudflare"`
		} `yaml:"blocs"`
		Cloudflare cf `yaml:"cloudflare"`
	}

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		t.Fatalf("the file no longer parses: %v\n%s", err, data)
	}

	if b, ok := doc.Blocs[bloc]; ok {
		return b.Cloudflare.Path, b.Cloudflare.Zone
	}

	return doc.Cloudflare.Path, doc.Cloudflare.Zone
}

const tokenFixture = `# the fleet's blocs
blocs:
  lab-a:
    provider: pve
    # lab-a has no cloudflare block yet
  lab-b:
    provider: pve
    cloudflare:
      zone: example.com
  lab-c:
    provider: pve
    cloudflare:
      zone: example.net
      api_token_vault_path: secret/old/cloudflare:api_token
  lab-d:
    provider: pve
    cloudflare:
      zone: example.org
      api_token: fake-literal-token
`

func TestSetCloudflareTokenVaultPathRecordsThePath(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, bloc, zone string
	}{
		{"a bloc with no cloudflare block", "lab-a", ""},
		{"a bloc with a cloudflare block", "lab-b", "example.com"},
		{"a bloc with another path", "lab-c", "example.net"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := writeBaseFixture(t, tokenFixture)
			cfg := &config.Config{Name: tc.bloc, SourcePath: p}
			ref := "secret/" + tc.bloc + "/cloudflare:api_token"

			err := config.SetCloudflareTokenVaultPath(cfg, ref)
			if err != nil {
				t.Fatal(err)
			}

			if got, zone := tokenPathOf(t, p, tc.bloc); got != ref || zone != tc.zone {
				t.Errorf("the file holds path %q and zone %q, want %q and %q", got, zone, ref, tc.zone)
			}

			if cfg.Cloudflare == nil || cfg.Cloudflare.APITokenVaultPath != ref {
				t.Errorf("cfg holds %+v, want the path", cfg.Cloudflare)
			}

			data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
			for _, want := range []string{"# the fleet's blocs", "# lab-a has no cloudflare block yet", "api_token_vault_path: secret/old/cloudflare:api_token", "zone: example.org"} {
				if tc.bloc == "lab-c" && strings.Contains(want, "secret/old") {
					continue
				}

				if !strings.Contains(string(data), want) {
					t.Errorf("the rewrite lost %q:\n%s", want, data)
				}
			}

		})
	}
}

func TestSetCloudflareTokenVaultPathOnAFlatFile(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, "name: lab-f\nprovider: pve\n")
	cfg := &config.Config{Name: "lab-f", SourcePath: p}

	err := config.SetCloudflareTokenVaultPath(cfg, "secret/lab-f/cloudflare:api_token")
	if err != nil {
		t.Fatal(err)
	}

	if got, _ := tokenPathOf(t, p, "lab-f"); got != "secret/lab-f/cloudflare:api_token" {
		t.Errorf("path = %q", got)
	}
}

func TestSetCloudflareTokenVaultPathLeavesTheSamePathAlone(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, tokenFixture)

	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}

	err = config.SetCloudflareTokenVaultPath(&config.Config{Name: "lab-c", SourcePath: p}, "secret/old/cloudflare:api_token")
	if err != nil {
		t.Fatal(err)
	}

	after, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}

	if !os.SameFile(before, after) {
		t.Error("the file was rewritten though it already named the path")
	}
}

func TestSetCloudflareTokenVaultPathRefuses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, bloc, ref string
		want            error
	}{
		{"a bloc that holds a literal token", "lab-d", "secret/lab-d/cloudflare:api_token", config.ErrCloudflareTokenLiteral},
		{"a ref with no key", "lab-a", "secret/lab-a/cloudflare", config.ErrInvalidSecretRef},
		{"a ref with an empty key", "lab-a", "secret/lab-a/cloudflare:", config.ErrInvalidSecretRef},
		{"a ref with an empty path", "lab-a", ":api_token", config.ErrInvalidSecretRef},
		{"a ref with a space", "lab-a", "secret/lab a/cloudflare:api_token", config.ErrInvalidSecretRef},
		{"a ref with a line break", "lab-a", "secret/lab-a/cloudflare:api_token\nx: y", config.ErrInvalidSecretRef},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := writeBaseFixture(t, tokenFixture)

			err := config.SetCloudflareTokenVaultPath(&config.Config{Name: tc.bloc, SourcePath: p}, tc.ref)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}

			data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
			if string(data) != tokenFixture {
				t.Errorf("a refusal changed the file:\n%s", data)
			}

			if strings.Contains(err.Error(), "fake-literal-token") {
				t.Errorf("the refusal quotes the literal token: %v", err)
			}
		})
	}
}

func TestSetCloudflareTokenVaultPathNeedsASourceFile(t *testing.T) {
	t.Parallel()

	err := config.SetCloudflareTokenVaultPath(&config.Config{Name: "lab-a"}, "secret/lab-a/cloudflare:api_token")
	if !errors.Is(err, config.ErrNoSourcePath) {
		t.Fatalf("err = %v, want ErrNoSourcePath", err)
	}
}

func TestSetCloudflareTokenVaultPathChangesOnlyThePath(t *testing.T) {
	t.Parallel()

	const held = "# head\r\nblocs:\r\n\r\n  lab-a:   # the lab\r\n    cloudflare:\r\n      zone:    'example.com'\r\n      api_token_vault_path: secret/old/cloudflare:api_token   # keep\r\n"

	p := writeBaseFixture(t, held)

	err := config.SetCloudflareTokenVaultPath(&config.Config{Name: "lab-a", SourcePath: p}, "secret/new/cloudflare:api_token")
	if err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	if want := strings.Replace(held, "secret/old/", "secret/new/", 1); string(data) != want {
		t.Errorf("the file is %q, want %q", data, want)
	}

	backups, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".*.backup-*"))
	if len(backups) != 1 {
		t.Errorf("the backups are %v", backups)
	}
}

func TestSetCloudflareTokenVaultPathRefusesAFileItCannotSplice(t *testing.T) {
	t.Parallel()

	const held = "blocs:\n  lab-a:\n    cloudflare: {zone: example.com}\n"

	p := writeBaseFixture(t, held)
	cfg := &config.Config{Name: "lab-a", SourcePath: p}

	err := config.SetCloudflareTokenVaultPath(cfg, "secret/lab-a/cloudflare:api_token")
	if !errors.Is(err, config.ErrBlocEditUnsafe) || !strings.Contains(err.Error(), "flow map") {
		t.Errorf("a flow map gave %v", err)
	}

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	if string(data) != held || cfg.Cloudflare != nil {
		t.Errorf("a refused write left cfg %+v and the file\n%s", cfg.Cloudflare, data)
	}
}
