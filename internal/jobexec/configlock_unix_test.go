//go:build unix

package jobexec

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// heldConfigFile takes the lock of the config file under stateHome until
// the test ends, as an edit of the bloc's definition holds it.
func heldConfigFile(t *testing.T, stateHome string) {
	t.Helper()

	release, err := lockConfigFile(t.Context(), stateHome)
	must(t, err)
	t.Cleanup(release)
}

func TestFQDNsPopulateWaitsForAnEditOfTheConfig(t *testing.T) {
	t.Parallel()

	f := fqdnsFakeWith(t, "x.example.org")
	heldConfigFile(t, f.state)

	code, got := runFQDNs(t, f)
	wantRefused(t, code, got, fqdnsStepPopulate, blocenv.CodeBlocConfigBusy)

	if len(f.asked) != 0 {
		t.Errorf("a run that lacks the config file's lock asked the vault: %q", f.asked)
	}
}

func TestIngressTokenSetWaitsForAnEditOfTheConfig(t *testing.T) {
	t.Parallel()

	f := tokenFakeWith(t)
	heldConfigFile(t, f.s.stateHome)

	code, got := runTokenSet(t, f, testCFToken)
	wantRefused(t, code, got, ingressStepWrite, blocenv.CodeBlocConfigBusy)

	held, err := os.ReadFile(f.file)
	must(t, err)

	if f.v.sets != 0 || string(held) != tokenConfigFile {
		t.Errorf("a run that lacks the config file's lock wrote the token %d times and left the config\n%s", f.v.sets, held)
	}
}

func TestIngressTokenSetThatLeavesTheConfigAloneNeedsNoLock(t *testing.T) {
	t.Parallel()

	f := tokenFakeWith(t)
	f.cfg.Cloudflare.APITokenVaultPath = testCFTokenRef
	heldConfigFile(t, f.s.stateHome)

	code, _ := runTokenSet(t, f, testCFToken)
	if code != 0 || f.v.sets != 1 {
		t.Errorf("a run that writes only the vault = %d with %d writes, want 0 with 1", code, f.v.sets)
	}
}

func TestHoldersSetWaitsForAnEditOfTheConfig(t *testing.T) {
	t.Parallel()

	f := holdersFakeWith(t, holdersEnv(t, []string{armoredHolder(t, 0)}, "1", 1024))
	heldConfigFile(t, f.state)

	code, got := runHolders(t, f)
	wantRefused(t, code, got, holdersStepWrite, blocenv.CodeBlocConfigBusy)

	held, err := os.ReadFile(f.cfgPath)
	must(t, err)

	if string(held) != holdersBlocConfig {
		t.Errorf("a run that lacks the config file's lock left the config\n%s", held)
	}

	_, err = os.Stat(filepath.Join(f.blocDir, holdersDir))
	if !os.IsNotExist(err) {
		t.Errorf("a run that lacks the config file's lock wrote key files: %v", err)
	}
}

// A command that writes the config file by hand takes the same lock as the
// verbs that do.
func TestLockHostConfigFileHoldsTheVerbsLock(t *testing.T) {
	t.Setenv("OCFP_HOME", t.TempDir())

	release, err := LockHostConfigFile(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, err = lockConfigFile(t.Context(), config.StateHome())

	var refusal *mgmtenv.Refusal
	if !errors.As(err, &refusal) || refusal.Code != blocenv.CodeBlocConfigBusy {
		t.Errorf("a second holder got %v", err)
	}
}
