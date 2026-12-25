//go:build unix

package jobexec

import (
	"errors"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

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
