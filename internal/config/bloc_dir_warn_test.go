package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Stopping the inception vault while it holds the only copy of the bloc's
// secrets takes them away, so neither the split layout's notice nor the
// refusal of two vaults says how to stop it unless ocfp can read the marker
// that says the secrets have moved.
func TestInceptionVaultStopAdviceNeedsTheMarker(t *testing.T) {
	const keepUp = "the inception vault must keep running until the bloc's secrets have moved"

	putFile := func(t *testing.T, path string) {
		t.Helper()

		err := os.MkdirAll(filepath.Dir(path), 0o700)
		if err != nil {
			t.Fatal(err)
		}

		err = os.WriteFile(path, []byte("x"), 0o600)
		if err != nil {
			t.Fatal(err)
		}
	}

	cases := map[string]struct {
		mark func(t *testing.T, path string)
		stop bool
	}{
		"absent":  {mark: func(*testing.T, string) {}},
		"present": {mark: putFile, stop: true},
		"unreadable": {mark: func(t *testing.T, path string) {
			t.Helper()
			putFile(t, filepath.Join(path, "x"))
		}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			bloc := "ocfp-lab-stopadvice-" + name

			t.Setenv("OCFP_HOME", "")
			t.Setenv("HOME", filepath.Join(root, "home"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
			t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))

			xdgDir := filepath.Join(root, "data", "ocfp", bloc)

			putFile(t, filepath.Join(xdgDir, "ssh", "id_ed25519"))
			putFile(t, filepath.Join(root, "home", ".ocfp", bloc, "vault", "root.key"))
			tc.mark(t, filepath.Join(root, "state", "ocfp", bloc, VaultMigratedMarker))

			// The notice comes once in a process, and a second run of the test
			// in one process needs it again.
			mixedBlocDirWarned.Delete(bloc)

			notice := captureStderr(t, func() {
				_, err := OcfpBlocDir(bloc)
				if err != nil {
					t.Errorf("OcfpBlocDir() error = %v", err)
				}
			})

			if got := strings.Contains(notice, "tmux kill-session -t "+bloc+"-inception-vault"); got != tc.stop {
				t.Errorf("notice %q says how to stop the vault: %v, want %v", notice, got, tc.stop)
			}

			if got := strings.Contains(notice, "ocfp config migrate"); got != tc.stop {
				t.Errorf("notice %q names config migrate: %v, want %v", notice, got, tc.stop)
			}

			if got := strings.Contains(notice, keepUp); got == tc.stop {
				t.Errorf("notice %q says to keep the vault up: %v, want %v", notice, got, !tc.stop)
			}

			putFile(t, filepath.Join(xdgDir, "vault", "root.key"))

			_, err := OcfpBlocDir(bloc)
			if err == nil {
				t.Fatal("OcfpBlocDir() took one of two vaults")
			}

			if got := strings.Contains(err.Error(), "tmux kill-session"); got != tc.stop {
				t.Errorf("refusal %q says how to stop the vault: %v, want %v", err, got, tc.stop)
			}
		})
	}
}
