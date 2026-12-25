package jobexec

import (
	"os"
	"path/filepath"
	"testing"
)

// TestStratosPresentFollowsTheGateMarker checks that the console counts as
// present only while the stratos verb's gate marker for the bloc's CF is
// on the host, that a sibling bloc's marker never counts, and that a marker
// that cannot be read, or a bloc name that cannot name a directory, is an
// error rather than an absent console.
func TestStratosPresentFollowsTheGateMarker(t *testing.T) {
	t.Parallel()

	state := t.TempDir()
	mark := func(bloc string) string { return filepath.Join(state, stratosState, bloc+"-ocf", "gate-passed") }

	err := os.MkdirAll(filepath.Dir(mark("lab")), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(mark("lab"), []byte("2026-12-11T00:00:00Z\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// A file where the env's state directory belongs, and a directory where
	// the marker belongs, fail the read for every user, root included.
	err = os.WriteFile(filepath.Dir(mark("blocked")), nil, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.MkdirAll(mark("odd"), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		state, bloc  string
		present, bad bool
	}{
		{state: state, bloc: "lab", present: true},
		{state: state, bloc: "other"},
		{state: state, bloc: "blocked", bad: true},
		{state: state, bloc: "odd", bad: true},
		{state: state, bloc: "", bad: true},
		{state: state, bloc: ".", bad: true},
		{state: state, bloc: "..", bad: true},
		{state: state, bloc: "../lab", bad: true},
		{state: state, bloc: `lab\x`, bad: true},
		{state: state, bloc: "a/lab", bad: true},
		{state: "", bloc: "lab", bad: true},
	} {
		present, err := StratosPresent(tc.state, tc.bloc)
		if present != tc.present || (err != nil) != tc.bad {
			t.Errorf("the bloc %q has the console %v, with error %v", tc.bloc, present, err)
		}
	}
}
