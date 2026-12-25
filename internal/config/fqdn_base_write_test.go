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

func writeBaseFixture(t *testing.T, body string) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), "config.yml")

	err := os.WriteFile(p, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

// baseOf reads fqdns.base of the named bloc, which a blocs: map or a flat
// file holds, straight from the file.
func baseOf(t *testing.T, p, bloc string) string {
	t.Helper()

	data, err := os.ReadFile(p) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	var doc struct {
		Blocs map[string]struct {
			FQDNs struct{ Base string } `yaml:"fqdns"`
		} `yaml:"blocs"`
		FQDNs struct{ Base string } `yaml:"fqdns"`
	}

	err = yaml.Unmarshal(data, &doc)
	if err != nil {
		t.Fatalf("the file no longer parses: %v\n%s", err, data)
	}

	if b, ok := doc.Blocs[bloc]; ok {
		return b.FQDNs.Base
	}

	return doc.FQDNs.Base
}

const baseFixture = `# the fleet's blocs
blocs:
  lab-a:
    provider: pve
    fqdns:
      base: old.example.com
      ocf:
        system: sys.example.com
  lab-b:
    provider: pve
    # lab-b has no fqdns yet
  lab-c:
    provider: pve
    fqdns:
      ocf:
        system: sys.example.net
`

func TestSetFQDNBaseReplacesTheBase(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, baseFixture)
	cfg := &config.Config{Name: "lab-a", SourcePath: p}

	err := config.SetFQDNBase(cfg, "new.example.com")
	if err != nil {
		t.Fatal(err)
	}

	if got := baseOf(t, p, "lab-a"); got != "new.example.com" {
		t.Errorf("base = %q", got)
	}

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	for _, want := range []string{"# the fleet's blocs", "# lab-b has no fqdns yet", "system: sys.example.com", "system: sys.example.net"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the rewrite lost %q:\n%s", want, data)
		}
	}

	if cfg.FQDNs == nil || cfg.FQDNs.Base != "new.example.com" {
		t.Errorf("the loaded config holds %+v", cfg.FQDNs)
	}
}

func TestSetFQDNBaseAddsTheBlock(t *testing.T) {
	t.Parallel()

	for _, bloc := range []string{"lab-b", "lab-c"} {
		p := writeBaseFixture(t, baseFixture)

		err := config.SetFQDNBase(&config.Config{Name: bloc, SourcePath: p}, "new.example.com")
		if err != nil {
			t.Fatalf("%s: %v", bloc, err)
		}

		if got := baseOf(t, p, bloc); got != "new.example.com" {
			t.Errorf("%s: base = %q", bloc, got)
		}

		// The other blocs keep what they held.
		if got := baseOf(t, p, "lab-a"); got != "old.example.com" {
			t.Errorf("%s: lab-a base = %q", bloc, got)
		}
	}
}

func TestSetFQDNBaseKeepsAnExistingBaseUntouched(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, baseFixture)

	before, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}

	err = config.SetFQDNBase(&config.Config{Name: "lab-a", SourcePath: p}, "old.example.com")
	if err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	after, _ := os.Stat(p)

	if string(data) != baseFixture || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("the same base rewrote the file:\n%s", data)
	}
}

func TestSetFQDNBaseWritesAFlatConfig(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, "name: lab-f\nprovider: pve\n")

	err := config.SetFQDNBase(&config.Config{Name: "lab-f", SourcePath: p}, "flat.example.com")
	if err != nil {
		t.Fatal(err)
	}

	if got := baseOf(t, p, "lab-f"); got != "flat.example.com" {
		t.Errorf("base = %q", got)
	}
}

func TestSetFQDNBaseRefusesWhatItCannotPlace(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, baseFixture)

	err := config.SetFQDNBase(&config.Config{Name: "lab-z", SourcePath: p}, "x.example.com")
	if !errors.Is(err, config.ErrBlocNotDefined) {
		t.Errorf("an unknown bloc gave %v", err)
	}

	err = config.SetFQDNBase(&config.Config{Name: "lab-a"}, "x.example.com")
	if err == nil {
		t.Error("a config with no source path was written")
	}

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	if string(data) != baseFixture {
		t.Errorf("a refused write changed the file:\n%s", data)
	}
}

func TestValidateFQDNBase(t *testing.T) {
	t.Parallel()

	for _, ok := range []string{"example.com", "lab-1.example.com", "a.b.c.d", "xn--bcher-kva.example", "9.example.com"} {
		if err := config.ValidateFQDNBase(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}

	long := strings.Repeat("a", 64) + ".com"

	for _, bad := range []string{"", "example", "Example.com", "example..com", ".example.com", "example.com.", "-a.example.com",
		"a-.example.com", "a_b.example.com", "exa mple.com", "example.com\nx: y", "*.example.com", "https://example.com", long,
		strings.Repeat("a.", 130) + "com"} {
		err := config.ValidateFQDNBase(bad)
		if !errors.Is(err, config.ErrInvalidFQDNBase) {
			t.Errorf("%q gave %v", bad, err)
		}
	}
}

func TestSetFQDNBaseRefusesAMalformedBase(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, baseFixture)

	err := config.SetFQDNBase(&config.Config{Name: "lab-a", SourcePath: p}, "bad base\nx: y")
	if !errors.Is(err, config.ErrInvalidFQDNBase) {
		t.Errorf("got %v", err)
	}

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	if string(data) != baseFixture {
		t.Errorf("a refused base changed the file:\n%s", data)
	}
}

func TestSetFQDNBaseChangesOnlyTheBase(t *testing.T) {
	t.Parallel()

	const held = "# head\r\nblocs:\r\n\r\n  lab-a:   # the lab\r\n    name: lab-a\r\n    fqdns:\r\n      base: 'old.example.com'   # keep\r\n"

	p := writeBaseFixture(t, held)

	err := config.SetFQDNBase(&config.Config{Name: "lab-a", SourcePath: p}, "new.example.com")
	if err != nil {
		t.Fatal(err)
	}

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	if want := strings.Replace(held, "old.example.com", "new.example.com", 1); string(data) != want {
		t.Errorf("the file is %q, want %q", data, want)
	}

	backups, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".*.backup-*"))
	if len(backups) != 1 {
		t.Errorf("the backups are %v", backups)
	}
}

func TestSetFQDNBaseRefusesAFileItCannotSplice(t *testing.T) {
	t.Parallel()

	const held = "blocs:\n  lab-a:\n    name: lab-a\n    fqdns: {base: old.example.com}\n"

	p := writeBaseFixture(t, held)

	err := config.SetFQDNBase(&config.Config{Name: "lab-a", SourcePath: p}, "new.example.com")
	if !errors.Is(err, config.ErrBlocEditUnsafe) || !strings.Contains(err.Error(), "flow map") {
		t.Errorf("a flow map gave %v", err)
	}

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	if string(data) != held {
		t.Errorf("a refused write changed the file:\n%s", data)
	}
}
