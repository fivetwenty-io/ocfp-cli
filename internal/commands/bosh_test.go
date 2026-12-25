package commands

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// exampleInventory is an inventory of one director with two deployments.
func exampleInventory() boshinventory.Inventory {
	return boshinventory.Inventory{Directors: []boshinventory.Director{{
		Name:    "lab-mgmt",
		Version: "282.0.1 (00000000)",
		Deployments: []boshinventory.Deployment{
			{Name: "hand-made", Environment: ""},
			{Name: "lab-mgmt-vault", Environment: "lab-mgmt"},
		},
	}}}
}

// noBlocFacts is the facts of a host that resolves no bloc.
func noBlocFacts() blocFacts { return blocFacts{} }

// runBoshInventory runs bosh inventory with args over read, on a host that
// resolves no bloc, and returns its stdout, its stderr, and its error.
func runBoshInventory(t *testing.T, read inventoryReadFunc, args ...string) (string, string, error) {
	t.Helper()

	return runBoshInventoryFacts(t, read, noBlocFacts, args...)
}

// runBoshInventoryFacts runs bosh inventory with args over read and facts,
// and returns its stdout, its stderr, and its error.
func runBoshInventoryFacts(t *testing.T, read inventoryReadFunc, facts blocFactsFunc, args ...string) (string, string, error) {
	t.Helper()

	cmd := newBoshCmd(read, facts)

	var stdout, stderr bytes.Buffer

	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"inventory"}, args...))

	err := cmd.ExecuteContext(context.Background())

	return stdout.String(), stderr.String(), err
}

// TestBoshInventoryWritesOneLineOfJSON checks the exact line the JSON output
// writes, and that a director the read left out is named on stderr only.
func TestBoshInventoryWritesOneLineOfJSON(t *testing.T) {
	t.Parallel()

	read := func(_ context.Context, skipped func(string)) (boshinventory.Inventory, error) {
		skipped("lab-gone")

		return exampleInventory(), nil
	}

	out, errOut, err := runBoshInventory(t, read, "--output", "json")
	if err != nil {
		t.Fatal(err)
	}

	want := `{"directors":[{"name":"lab-mgmt","version":"282.0.1 (00000000)","deployments":[` +
		`{"name":"hand-made","environment":""},{"name":"lab-mgmt-vault","environment":"lab-mgmt"}]}]}` + "\n"
	if out != want {
		t.Fatalf("stdout is\n%s\nwant\n%s", out, want)
	}

	if !strings.Contains(errOut, "lab-gone") || strings.Contains(out, "lab-gone") {
		t.Fatalf("the left-out director is named as stdout %q, stderr %q", out, errOut)
	}
}

// TestBoshInventoryWritesAnEmptyListForNoDirectors checks that a host with
// no director writes an empty list rather than null.
func TestBoshInventoryWritesAnEmptyListForNoDirectors(t *testing.T) {
	t.Parallel()

	read := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		return boshinventory.Inventory{Directors: []boshinventory.Director{}}, nil
	}

	out, _, err := runBoshInventory(t, read, "--output", "json")
	if err != nil || out != "{\"directors\":[]}\n" {
		t.Fatalf("bosh inventory = %q, %v", out, err)
	}
}

// TestBoshInventoryTextOutput checks the text output's lines.
func TestBoshInventoryTextOutput(t *testing.T) {
	t.Parallel()

	read := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		return exampleInventory(), nil
	}

	out, _, err := runBoshInventory(t, read)
	if err != nil {
		t.Fatal(err)
	}

	want := "lab-mgmt  282.0.1 (00000000)\n  hand-made  -\n  lab-mgmt-vault  lab-mgmt\n"
	if out != want {
		t.Fatalf("stdout is\n%s\nwant\n%s", out, want)
	}
}

// TestBoshInventoryShowsTheKitAndWritesTheExodus checks that the text
// output names each deployment's kit and version from its exodus, and that
// the JSON output writes the exodus fields the read kept.
func TestBoshInventoryShowsTheKitAndWritesTheExodus(t *testing.T) {
	t.Parallel()

	read := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		inv := exampleInventory()
		inv.Directors[0].Deployments[1].Exodus = map[string]string{"kit_name": "vault", "kit_version": "2.1.0"}

		return inv, nil
	}

	out, _, err := runBoshInventory(t, read)
	if err != nil {
		t.Fatal(err)
	}

	want := "lab-mgmt  282.0.1 (00000000)\n  hand-made  -\n  lab-mgmt-vault  lab-mgmt  vault 2.1.0\n"
	if out != want {
		t.Fatalf("stdout is\n%s\nwant\n%s", out, want)
	}

	out, _, err = runBoshInventory(t, read, "--output", "json")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(out, `{"name":"lab-mgmt-vault","environment":"lab-mgmt","exodus":{"kit_name":"vault","kit_version":"2.1.0"}}`) {
		t.Fatalf("the JSON output does not write the exodus fields:\n%s", out)
	}
}

// TestBoshInventoryFailsWithNothingOnStdout checks that a failed read and
// an unknown output format write nothing to stdout and exit with code 1.
func TestBoshInventoryFailsWithNothingOnStdout(t *testing.T) {
	t.Parallel()

	failed := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		return boshinventory.Inventory{}, boshinventory.ErrNoDirectorRead
	}

	out, _, err := runBoshInventory(t, failed, "--output", "json")
	if !errors.Is(err, boshinventory.ErrNoDirectorRead) || out != "" || ExitCode(err) != 1 {
		t.Fatalf("a failed read: stdout %q, error %v", out, err)
	}

	called := false
	read := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		called = true

		return exampleInventory(), nil
	}

	out, _, err = runBoshInventory(t, read, "--output", "yaml")
	if !errors.Is(err, errBoshOutput) || out != "" || called {
		t.Fatalf("--output yaml: stdout %q, error %v, read %v", out, err, called)
	}
}

// TestBoshInventoryTakesNoArguments checks that the command refuses an
// argument, so nothing but its flags ever shapes what it reads.
func TestBoshInventoryTakesNoArguments(t *testing.T) {
	t.Parallel()

	read := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		t.Error("the inventory was read")

		return boshinventory.Inventory{}, nil
	}

	_, _, err := runBoshInventory(t, read, "lab-mgmt")
	if err == nil {
		t.Fatal("bosh inventory took an argument")
	}
}

// TestBoshInventoryWritesSecretsMoved checks that the JSON output states
// whether the bloc's secrets moved, as true and as false, and leaves the
// fact out when the host resolves no bloc, while the text output never
// shows it.
func TestBoshInventoryWritesSecretsMoved(t *testing.T) {
	t.Parallel()

	read := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		return boshinventory.Inventory{Directors: []boshinventory.Director{}}, nil
	}

	for _, moved := range []bool{true, false} {
		facts := func() blocFacts { return blocFacts{SecretsMoved: &moved} }

		out, _, err := runBoshInventoryFacts(t, read, facts, "--output", "json")
		if err != nil {
			t.Fatal(err)
		}

		want := `{"directors":[],"secretsMoved":` + map[bool]string{true: "true", false: "false"}[moved] + "}\n"
		if out != want {
			t.Fatalf("stdout is\n%s\nwant\n%s", out, want)
		}

		out, _, err = runBoshInventoryFacts(t, read, facts)
		if err != nil || out != "No BOSH directors found.\n" {
			t.Fatalf("the text output is %q, %v", out, err)
		}
	}
}

// TestBlocFactsForReadsTheMigratedMarker checks that the secrets-moved fact
// follows the bloc's vault-migrated marker, and that no bloc states no
// fact.
func TestBlocFactsForReadsTheMigratedMarker(t *testing.T) {
	t.Setenv("OCFP_HOME", t.TempDir())

	if got := blocFactsFor(""); got.SecretsMoved != nil {
		t.Fatalf("no bloc states secrets moved as %v", *got.SecretsMoved)
	}

	got := blocFactsFor("lab")
	if got.SecretsMoved == nil || *got.SecretsMoved {
		t.Fatalf("a bloc with no marker states secrets moved as %v", got.SecretsMoved)
	}

	err := vault.RecordBlocVaultMigrated("lab")
	if err != nil {
		t.Fatal(err)
	}

	got = blocFactsFor("lab")
	if got.SecretsMoved == nil || !*got.SecretsMoved {
		t.Fatalf("a bloc with its marker states secrets moved as %v", got.SecretsMoved)
	}

	got = blocFactsFor("other")
	if got.SecretsMoved == nil || *got.SecretsMoved {
		t.Fatalf("a sibling bloc's marker counts for another bloc: %v", got.SecretsMoved)
	}
}

// TestBoshInventoryLeavesOutAnUnreadableMigratedMarker checks that a
// vault-migrated marker the host cannot read is no answer. The JSON output
// says true with the marker, false without it, and leaves the fact out
// when the marker cannot be read, while stderr says why.
func TestBoshInventoryLeavesOutAnUnreadableMigratedMarker(t *testing.T) {
	t.Setenv("OCFP_HOME", t.TempDir())

	err := vault.RecordBlocVaultMigrated("moved")
	if err != nil {
		t.Fatal(err)
	}

	// A file where the bloc's state directory belongs fails the read for
	// every user, root included.
	err = os.WriteFile(filepath.Join(config.StateHome(), "blocked"), nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// A directory where the marker belongs is there, and is no marker.
	err = os.MkdirAll(filepath.Join(config.StateHome(), "odd", vault.MigratedMarkerName), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	read := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		return boshinventory.Inventory{Directors: []boshinventory.Director{}}, nil
	}

	for _, tc := range []struct{ bloc, fact, reason string }{
		{"moved", `"secretsMoved":true,`, ""},
		{"absent", `"secretsMoved":false,`, ""},
		{"blocked", "", "not a directory"},
		{"odd", "", "not a regular file"},
	} {
		facts := func() blocFacts { return blocFactsFor(tc.bloc) }

		out, errOut, err := runBoshInventoryFacts(t, read, facts, "--output", "json")
		if err != nil {
			t.Fatalf("%s: %v", tc.bloc, err)
		}

		if want := `{"directors":[],` + tc.fact + `"stratosPresent":false}` + "\n"; out != want {
			t.Errorf("%s: stdout is\n%s\nwant\n%s", tc.bloc, out, want)
		}

		switch {
		case tc.reason == "" && errOut != "":
			t.Errorf("%s: stderr is %q, want nothing", tc.bloc, errOut)
		case tc.reason != "" && (!strings.Contains(errOut, "secretsMoved is left out") || !strings.Contains(errOut, tc.reason)):
			t.Errorf("%s: stderr is %q, want why secretsMoved is left out", tc.bloc, errOut)
		}
	}
}

// TestBoshInventoryWritesStratosPresent checks that the JSON output states
// whether the bloc's Stratos console is present, after secretsMoved.
func TestBoshInventoryWritesStratosPresent(t *testing.T) {
	t.Parallel()

	read := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		return boshinventory.Inventory{Directors: []boshinventory.Director{}}, nil
	}

	moved, present := true, false
	facts := func() blocFacts { return blocFacts{SecretsMoved: &moved, StratosPresent: &present} }

	out, _, err := runBoshInventoryFacts(t, read, facts, "--output", "json")
	if err != nil {
		t.Fatal(err)
	}

	want := `{"directors":[],"secretsMoved":true,"stratosPresent":false}` + "\n"
	if out != want {
		t.Fatalf("stdout is\n%s\nwant\n%s", out, want)
	}
}

// TestBlocFactsForReadsTheStratosGateMarker checks that the Stratos fact
// follows the stratos verb's gate marker for the bloc's CF, and that no
// bloc states no fact.
func TestBlocFactsForReadsTheStratosGateMarker(t *testing.T) {
	t.Setenv("OCFP_HOME", t.TempDir())

	if got := blocFactsFor(""); got.StratosPresent != nil {
		t.Fatalf("no bloc states the console as %v", *got.StratosPresent)
	}

	got := blocFactsFor("lab")
	if got.StratosPresent == nil || *got.StratosPresent {
		t.Fatalf("a bloc with no marker states the console as %v", got.StratosPresent)
	}

	dir := filepath.Join(config.StateHome(), "stratos", "lab-ocf")

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, "gate-passed"), []byte("2026-12-11T00:00:00Z\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	got = blocFactsFor("lab")
	if got.StratosPresent == nil || !*got.StratosPresent {
		t.Fatalf("a bloc with its marker states the console as %v", got.StratosPresent)
	}
}

// TestBoshInventoryLeavesOutAnUnreadableStratosMarker checks that a console
// marker the host cannot read is no answer: the JSON output leaves
// stratosPresent out and still states secretsMoved, and stderr says why.
func TestBoshInventoryLeavesOutAnUnreadableStratosMarker(t *testing.T) {
	t.Setenv("OCFP_HOME", t.TempDir())

	// A directory where the marker belongs is there, and is no marker.
	err := os.MkdirAll(filepath.Join(config.StateHome(), "stratos", "lab-ocf", "gate-passed"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	read := func(context.Context, func(string)) (boshinventory.Inventory, error) {
		return boshinventory.Inventory{Directors: []boshinventory.Director{}}, nil
	}

	out, errOut, err := runBoshInventoryFacts(t, read, func() blocFacts { return blocFactsFor("lab") }, "--output", "json")
	if err != nil {
		t.Fatal(err)
	}

	if want := `{"directors":[],"secretsMoved":false}` + "\n"; out != want {
		t.Errorf("stdout is\n%s\nwant\n%s", out, want)
	}

	if !strings.Contains(errOut, "stratosPresent is left out") || !strings.Contains(errOut, "not a regular file") {
		t.Errorf("stderr is %q, want why stratosPresent is left out", errOut)
	}
}

// TestBlocEnvsKeepsOnlyTheBlocsOwnPlanes checks that bosh inventory keeps
// the bloc's mgmt and ocf environments and drops every other bloc's, even
// one whose name starts with the bloc's.
func TestBlocEnvsKeepsOnlyTheBlocsOwnPlanes(t *testing.T) {
	t.Parallel()

	keep := blocEnvs("ocfp-lab")

	for env, want := range map[string]bool{
		"ocfp-lab-mgmt":       true,
		"ocfp-lab-ocf":        true,
		"ocfp-lab-mgmt-extra": true,
		"ocfp-lab":            false,
		"ocfp-lab-dbell-mgmt": false,
		"ocfp-lab-dbell-ocf":  false,
		"ocfp-labs-mgmt":      false,
		"other-mgmt":          false,
		"ocfp-lab-mgmtx":      false,
	} {
		if got := keep(env); got != want {
			t.Errorf("keep(%q) = %v, want %v", env, got, want)
		}
	}
}

// TestInventoryBlocPrefersAnExplicitBlocThenTheEnrollment checks the order
// bosh inventory resolves its bloc in.
func TestInventoryBlocPrefersAnExplicitBlocThenTheEnrollment(t *testing.T) {
	t.Parallel()

	enrolled := func() (string, error) { return "lab-enrolled", nil }
	notEnrolled := func() (string, error) { return "", errors.New("no bloc file") }
	saved := func() string { return "lab-saved" }
	none := func() string { return "" }

	for _, tc := range []struct {
		name, flag, env string
		enrolled        func() (string, error)
		current         func() string
		want            string
	}{
		{"the --bloc flag", "lab-flag", "lab-env", enrolled, saved, "lab-flag"},
		{"OCFP_BLOC", "", "lab-env", enrolled, saved, "lab-env"},
		{"the host's enrollment", "", "", enrolled, saved, "lab-enrolled"},
		{"the current bloc on a host with no enrollment", "", "", notEnrolled, saved, "lab-saved"},
		{"nothing", "", "", notEnrolled, none, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := inventoryBlocOf(tc.flag, tc.env, tc.enrolled, tc.current); got != tc.want {
				t.Errorf("bloc = %q, want %q", got, tc.want)
			}
		})
	}
}
