package config_test

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

const holdersFixture = `# the fleet's blocs
blocs:
  lab-a:
    provider: stackit
    # lab-a deploys nothing of its own yet
  lab-b:
    provider: stackit
    deployments:
      bosh:
        mode: release
  lab-c:
    provider: stackit
    secrets_backend: vault
    deployments:
      vault:
        mode: dev
        seal_holders:
          - /old/holder-1.asc
          - /old/holder-2.asc
        seal_threshold: 2
  lab-d:
    provider: stackit
    deployments:
      openbao: release
`

// holdersOf loads the bloc from p as ocfp does and returns the seal
// holders and threshold of its secrets backend's entry.
func holdersOf(t *testing.T, p, bloc string) ([]string, any, *config.DeploymentEntry) {
	t.Helper()

	cfg, err := config.LoadWithParams(p, bloc)
	if err != nil {
		t.Fatalf("load %s: %v", bloc, err)
	}

	e := cfg.Deployments.Entry(cfg.SecretsBackendName())
	if e == nil {
		return nil, nil, nil
	}

	var out []string

	list, _ := e.Raw["seal_holders"].([]any)
	for _, v := range list {
		s, _ := v.(string)
		out = append(out, s)
	}

	return out, e.Raw["seal_threshold"], e
}

func TestSetSealHoldersAddsTheEntry(t *testing.T) {
	t.Parallel()

	want := []string{"/home/u/.ocfp/lab-a/seal-holders/holder-1.asc", "/home/u/.ocfp/lab-a/seal-holders/holder-2.asc", "/home/u/my keys/holder-3.asc"}

	for _, bloc := range []string{"lab-a", "lab-b"} {
		p := writeBaseFixture(t, holdersFixture)

		cfg, err := config.LoadWithParams(p, bloc)
		if err != nil {
			t.Fatal(err)
		}

		changed, err := config.SetSealHolders(cfg, want, 2)
		if err != nil || !changed {
			t.Fatalf("%s: SetSealHolders = %v, %v", bloc, changed, err)
		}

		got, threshold, _ := holdersOf(t, p, bloc)
		if !slices.Equal(got, want) || threshold != uint64(2) {
			t.Errorf("%s: holders %q threshold %#v", bloc, got, threshold)
		}

		data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
		for _, keep := range []string{"# the fleet's blocs", "# lab-a deploys nothing of its own yet", "mode: release", "- /old/holder-1.asc"} {
			if !strings.Contains(string(data), keep) {
				t.Errorf("%s: the rewrite lost %q:\n%s", bloc, keep, data)
			}
		}

		// The loaded config holds the new list as well.
		e := cfg.Deployments.Entry(cfg.SecretsBackendName())
		if e == nil || len(e.Raw["seal_holders"].([]any)) != len(want) { //nolint:forcetypeassert // a test's check
			t.Errorf("%s: the loaded config holds %+v", bloc, e)
		}
	}
}

func TestSetSealHoldersReplacesTheList(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, holdersFixture)

	cfg, err := config.LoadWithParams(p, "lab-c")
	if err != nil {
		t.Fatal(err)
	}

	want := []string{"/new/holder-1.asc", "/new/holder-2.asc", "/new/holder-3.asc"}

	changed, err := config.SetSealHolders(cfg, want, 3)
	if err != nil || !changed {
		t.Fatalf("SetSealHolders = %v, %v", changed, err)
	}

	got, threshold, e := holdersOf(t, p, "lab-c")
	if !slices.Equal(got, want) || threshold != uint64(3) || e.Mode != "dev" {
		t.Errorf("holders %q threshold %#v entry %+v", got, threshold, e)
	}

	// The other blocs keep what they held.
	if got, _, _ := holdersOf(t, p, "lab-a"); got != nil {
		t.Errorf("lab-a holds %q", got)
	}
}

func TestSetSealHoldersLeavesTheSameListAlone(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, holdersFixture)

	cfg, err := config.LoadWithParams(p, "lab-c")
	if err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(p) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}

	changed, err := config.SetSealHolders(cfg, []string{"/old/holder-1.asc", "/old/holder-2.asc"}, 2)
	if err != nil || changed {
		t.Fatalf("SetSealHolders = %v, %v", changed, err)
	}

	after, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	if string(after) != string(before) {
		t.Errorf("the file changed:\n%s", after)
	}
}

func TestSetSealHoldersRefuses(t *testing.T) {
	t.Parallel()

	p := writeBaseFixture(t, holdersFixture)

	cfg, err := config.LoadWithParams(p, "lab-d")
	if err != nil {
		t.Fatal(err)
	}

	_, err = config.SetSealHolders(cfg, []string{"/a.asc"}, 1)
	if !errors.Is(err, config.ErrDeploymentEntryNotMap) {
		t.Errorf("a scalar entry: %v", err)
	}

	_, err = config.SetSealHolders(&config.Config{Name: "lab-a"}, []string{"/a.asc"}, 1)
	if !errors.Is(err, config.ErrNoSourcePath) {
		t.Errorf("no source: %v", err)
	}

	cfg, err = config.LoadWithParams(p, "lab-a")
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range [][]string{nil, {"relative/holder.asc"}, {"/a.asc", ""}} {
		_, err = config.SetSealHolders(cfg, bad, 1)
		if err == nil {
			t.Errorf("paths %q were taken", bad)
		}
	}

	_, err = config.SetSealHolders(cfg, []string{"/a.asc"}, 0)
	if err == nil {
		t.Error("threshold 0 was taken")
	}

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	if string(data) != holdersFixture {
		t.Errorf("a refusal changed the file:\n%s", data)
	}
}

func TestSetSealHoldersAddsOnlyItsOwnLines(t *testing.T) {
	t.Parallel()

	const (
		head = "# head\nblocs:\n\n  lab-a:   # the lab\n    provider:   'stackit'\n    deployments:\n"
		bosh = "      bosh:    release   # keep\n"
	)

	p := writeBaseFixture(t, head+bosh)

	cfg, err := config.LoadWithParams(p, "lab-a")
	if err != nil {
		t.Fatal(err)
	}

	changed, err := config.SetSealHolders(cfg, []string{"/a.asc", "/b.asc"}, 2)
	if err != nil || !changed {
		t.Fatalf("SetSealHolders = %v, %v", changed, err)
	}

	added := "      " + cfg.SecretsBackendName() + ":\n        seal_holders: [/a.asc, /b.asc]\n        seal_threshold: 2\n"

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	if want := head + added + bosh; string(data) != want {
		t.Errorf("the file is %q, want %q", data, want)
	}
}

func TestSetSealHoldersRefusesAFileItCannotSplice(t *testing.T) {
	t.Parallel()

	for name, held := range map[string]string{
		"a flow map":     "blocs:\n  lab-a:\n    provider: stackit\n    deployments: {bosh: release}\n",
		"a merged block": "defaults: &d\n  bosh: release\nblocs:\n  lab-a:\n    provider: stackit\n    deployments:\n      <<: *d\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := writeBaseFixture(t, held)

			cfg, err := config.LoadWithParams(p, "lab-a")
			if err != nil {
				t.Fatal(err)
			}

			changed, err := config.SetSealHolders(cfg, []string{"/a.asc"}, 1)
			if !errors.Is(err, config.ErrBlocEditUnsafe) || changed {
				t.Errorf("SetSealHolders = %v, %v", changed, err)
			}

			data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
			if string(data) != held {
				t.Errorf("a refused write changed the file:\n%s", data)
			}
		})
	}
}
