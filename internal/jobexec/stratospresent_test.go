package jobexec

import (
	"os"
	"path/filepath"
	"testing"
)

// TestStratosPresentFollowsTheGateMarker checks that the console counts as
// present only while the stratos verb's gate marker for the bloc's CF is
// on the host, that a sibling bloc's marker never counts, and that a bloc
// name that cannot name a directory never reads outside the state home.
func TestStratosPresentFollowsTheGateMarker(t *testing.T) {
	t.Parallel()

	state := t.TempDir()

	if StratosPresent(state, "lab") {
		t.Fatal("a bloc with no marker has the console")
	}

	dir := filepath.Join(state, stratosState, "lab-ocf")

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(filepath.Join(dir, "gate-passed"), []byte("2026-12-11T00:00:00Z\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if !StratosPresent(state, "lab") {
		t.Fatal("a bloc with its marker has no console")
	}

	if StratosPresent(state, "other") {
		t.Fatal("a sibling bloc's marker counts for another bloc")
	}

	for _, bad := range []string{"", ".", "..", "../lab", `lab\x`, "a/lab"} {
		if StratosPresent(state, bad) {
			t.Fatalf("the bloc name %q has the console", bad)
		}
	}

	if StratosPresent("", "lab") {
		t.Fatal("no state home has the console")
	}
}
