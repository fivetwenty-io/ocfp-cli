package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

const editFixture = `# the operator's notes
defaults: &shared
  dns: [10.0.0.1]
blocs:
  # the other bloc
  other:
    provider: pve
    cloudflare:
      zone: other.example.test
  lab:
    provider: pve
    # who may reach the bastion
    allowed_ingress_ips:
      # the office
      - 203.0.113.7/32
      # the old office
      - 203.0.113.8/32
    cloudflare:
      zone: example.test # the public zone
      api_token: cf-token-value
    fqdns:
      base: lab.example.test
      mgmt:
        # kept
        shield: shield.lab.example.test
        grafana: grafana.lab.example.test
    network:
      cidr: 10.20.0.0/16 # agreed with the network team
    shared: *shared
`

func editFile(t *testing.T, body string) string {
	t.Helper()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(path, []byte(body), 0o640); err != nil { //nolint:gosec // the mode is what the test checks
		t.Fatal(err)
	}

	return path
}

func edited(t *testing.T, body string, edits ...config.BlocEdit) string {
	t.Helper()

	out, err := config.EditBloc([]byte(body), "lab", "config.yml", edits)
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

func TestEditBlocChangesOnlyWhatItNames(t *testing.T) {
	t.Parallel()

	got := edited(t, editFixture,
		config.BlocEdit{Path: []string{"cloudflare", "zone"}, Value: "new.example.test"},
		config.BlocEdit{Path: []string{"cloudflare", "enabled"}, Value: true},
		config.BlocEdit{Path: []string{"network", "dns"}, Value: []string{"10.20.0.2", "10.20.0.3"}},
		config.BlocEdit{Path: []string{"artifacts", "data", "disk_size_gib"}, Value: 200},
		config.BlocEdit{Path: []string{"allowed_ingress_ips"}, Value: []string{"203.0.113.7/32", "198.51.100.0/24"}},
		config.BlocEdit{Path: []string{"fqdns", "mgmt", "shield"}, Value: "backup.lab.example.test"},
		config.BlocEdit{Path: []string{"fqdns", "mgmt", "grafana"}, Remove: true},
	)

	for _, want := range []string{
		"# the operator's notes", "# the other bloc", "zone: other.example.test",
		"zone: new.example.test # the public zone", "enabled: true", "api_token: cf-token-value",
		"# who may reach the bastion", "# the office", "- 203.0.113.7/32", "- 198.51.100.0/24",
		"# kept", "shield: backup.lab.example.test", "cidr: 10.20.0.0/16 # agreed with the network team",
		"disk_size_gib: 200", "10.20.0.3", "shared: *shared", "defaults: &shared",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the edited file lacks %q:\n%s", want, got)
		}
	}

	for _, gone := range []string{"203.0.113.8", "grafana", "zone: example.test"} {
		if strings.Contains(got, gone) {
			t.Errorf("the edited file still holds %q:\n%s", gone, got)
		}
	}
}

func TestEditBlocQuotesAStringThatReadsAsAnotherType(t *testing.T) {
	t.Parallel()

	got := edited(t, editFixture, config.BlocEdit{Path: []string{"artifacts", "flavor"}, Value: "123"})
	if !strings.Contains(got, `flavor: "123"`) {
		t.Errorf("the string is not quoted:\n%s", got)
	}
}

func TestEditBlocFillsAnEmptyBlockAndAFlatFile(t *testing.T) {
	t.Parallel()

	got := edited(t, "blocs:\n  lab:\n    provider: pve\n    cloudflare:\n", config.BlocEdit{Path: []string{"cloudflare", "zone"}, Value: "a.example.test"})
	if !strings.Contains(got, "    cloudflare:\n      zone: a.example.test") {
		t.Errorf("the empty block was not filled:\n%s", got)
	}

	got = edited(t, "name: lab\nprovider: pve # note\n", config.BlocEdit{Path: []string{"egress_ranges"}, Value: []string{"203.0.113.7/32"}})
	if !strings.Contains(got, "egress_ranges") || !strings.Contains(got, "provider: pve # note") {
		t.Errorf("the flat file was not edited:\n%s", got)
	}
}

// A block that another bloc shares through an alias cannot be edited for
// one bloc alone.
func TestEditBlocRefusesASharedBlock(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"alias":  "net: &net\n  dns: [10.0.0.1]\nblocs:\n  lab:\n    provider: pve\n    network: *net\n",
		"anchor": "blocs:\n  lab:\n    provider: pve\n    network: &net\n      dns: [10.0.0.1]\n  other:\n    network: *net\n",
		"merge":  "net: &net\n  network:\n    cidr: 10.0.0.0/16\nblocs:\n  lab:\n    <<: *net\n    provider: pve\n",
		"scalar": "blocs:\n  lab:\n    provider: pve\n    network: none\n",
	} {
		_, err := config.EditBloc([]byte(body), "lab", "config.yml", []config.BlocEdit{{Path: []string{"network", "dns"}, Value: []string{"10.0.0.2"}}})
		if !errors.Is(err, config.ErrBlocEditUnsafe) {
			t.Errorf("%s: err = %v, want ErrBlocEditUnsafe", name, err)
		}
	}
}

func TestBlocHoldsKey(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]bool{"cloudflare.zone": true, "cloudflare.origin": false, "network.dns": false, "shared.dns": true} {
		if got := config.BlocHoldsKey([]byte(editFixture), "lab", strings.Split(path, ".")); got != want {
			t.Errorf("BlocHoldsKey(%s) = %v, want %v", path, got, want)
		}
	}
}

func TestReplaceConfigFileKeepsBackupsAndRefusesAChangedFile(t *testing.T) {
	t.Parallel()

	path := editFile(t, "one\n")

	for i, body := range []string{"two\n", "three\n", "four\n", "five\n", "six\n", "seven\n", "eight\n"} {
		held, err := os.ReadFile(path) //nolint:gosec // the test's own file
		if err != nil {
			t.Fatal(err)
		}

		checked := ""

		backup, err := config.ReplaceConfigFile(path, held, []byte(body), func(tmp string) error {
			checked = tmp

			return nil
		})
		if err != nil {
			t.Fatalf("write %d: %v", i, err)
		}

		if filepath.Dir(checked) != filepath.Dir(path) || filepath.Dir(backup) != filepath.Dir(path) {
			t.Errorf("the staged copy is %s and the backup %s", checked, backup)
		}

		old, err := os.ReadFile(backup) //nolint:gosec // the test's own file
		if err != nil || string(old) != string(held) {
			t.Errorf("the backup holds %q, %v, want %q", old, err, held)
		}

		for _, p := range []string{path, backup} {
			st, err := os.Stat(p)
			if err != nil || st.Mode().Perm() != 0o640 {
				t.Errorf("%s has the mode %v, %v", p, st.Mode(), err)
			}
		}
	}

	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1+config.ConfigBackups {
		t.Errorf("the directory holds %v", entries)
	}

	_, err = config.ReplaceConfigFile(path, []byte("one\n"), []byte("nine\n"), func(string) error { return nil })
	if !errors.Is(err, config.ErrConfigFileChanged) {
		t.Errorf("err = %v, want ErrConfigFileChanged", err)
	}

	bad := errors.New("no")

	_, err = config.ReplaceConfigFile(path, []byte("eight\n"), []byte("nine\n"), func(string) error { return bad })
	if !errors.Is(err, bad) {
		t.Errorf("err = %v, want the check's", err)
	}

	if b, _ := os.ReadFile(path); string(b) != "eight\n" { //nolint:gosec // the test's own file
		t.Errorf("a refused write left %q", b)
	}

	if after, _ := os.ReadDir(filepath.Dir(path)); len(after) != len(entries) {
		t.Errorf("a refused write left %v", after)
	}
}
