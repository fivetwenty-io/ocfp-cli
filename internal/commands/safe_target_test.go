package commands

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// isolateBlocState points ocfp's state directory, where a bloc's vault
// migration is recorded, at a fresh directory.
func isolateBlocState(t *testing.T) {
	t.Helper()

	t.Setenv("OCFP_HOME", "")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

// errSafeTargetMissing stands in for `safe` exiting non-zero because the
// requested target does not exist in ~/.saferc.
var errSafeTargetMissing = errors.New("exit status 1: target not found")

// TestSafeGetForBloc_PinsTargetPerInvocation guards the third cross-bloc path:
// `safe get` with no target reads from the single global current target, so a
// sibling bloc running `safe target` first silently redirects this bloc's
// credential lookup to the sibling's vault.
func TestSafeGetForBloc_PinsTargetPerInvocation(t *testing.T) {
	isolateBlocState(t)

	fake := newFakeRunner()
	fake.outputs["safe -T ocfp-lab-drgao-inception get secret/config/ocfp-lab-drgao/aws:region"] = []byte("us-east-1\n")
	fake.outputs["safe get secret/config/ocfp-lab-drgao/aws:region"] = []byte("WRONG-BLOC-VALUE\n")

	restore := installFakeRunner(fake)
	defer restore()

	out, err := safeGetForBloc(context.Background(), "ocfp-lab-drgao", "secret/config/ocfp-lab-drgao/aws:region")
	require.NoError(t, err)

	assert.Equal(t, "us-east-1", strings.TrimSpace(string(out)))
	assert.NotContains(t, string(out), "WRONG-BLOC-VALUE", "must not read the global current target")
}

// Deploying the bloc's mgmt vault registers its target before any secret
// moves, so an unmigrated bloc reads its inception vault even when the
// mgmt vault answers.
func TestSafeGetForBloc_UnmigratedBlocReadsInception(t *testing.T) {
	isolateBlocState(t)

	fake := newFakeRunner()
	fake.outputs["safe -T ocfp-lab-drgao-inception get secret/config/ocfp-lab-drgao/aws:region"] = []byte("eu-central-1\n")
	fake.outputs["safe -T ocfp-lab-drgao-mgmt get secret/config/ocfp-lab-drgao/aws:region"] = []byte("EMPTY-MGMT-VAULT\n")

	restore := installFakeRunner(fake)
	defer restore()

	out, err := safeGetForBloc(context.Background(), "ocfp-lab-drgao", "secret/config/ocfp-lab-drgao/aws:region")
	require.NoError(t, err)

	assert.Equal(t, "eu-central-1", strings.TrimSpace(string(out)))
}

// Once the migration is recorded, the mgmt vault owns the bloc's secrets
// and wins over a frozen inception vault that still answers.
func TestSafeGetForBloc_MigratedBlocReadsMgmt(t *testing.T) {
	isolateBlocState(t)
	require.NoError(t, vault.RecordBlocVaultMigrated("ocfp-lab-drgao"))

	fake := newFakeRunner()
	fake.outputs["safe -T ocfp-lab-drgao-mgmt get secret/config/ocfp-lab-drgao/aws:region"] = []byte("us-east-1\n")
	fake.outputs["safe -T ocfp-lab-drgao-inception get secret/config/ocfp-lab-drgao/aws:region"] = []byte("FROZEN-INCEPTION\n")

	restore := installFakeRunner(fake)
	defer restore()

	out, err := safeGetForBloc(context.Background(), "ocfp-lab-drgao", "secret/config/ocfp-lab-drgao/aws:region")
	require.NoError(t, err)

	assert.Equal(t, "us-east-1", strings.TrimSpace(string(out)))
}

// When the inception target is gone, the mgmt target is tried next, still
// explicitly, never the global current target.
func TestSafeGetForBloc_FallsBackToMgmtTarget(t *testing.T) {
	isolateBlocState(t)

	fake := newFakeRunner()
	fake.errs["safe -T ocfp-lab-drgao-inception get secret/config/ocfp-lab-drgao/aws:region"] = errSafeTargetMissing
	fake.outputs["safe -T ocfp-lab-drgao-mgmt get secret/config/ocfp-lab-drgao/aws:region"] = []byte("us-east-1\n")

	restore := installFakeRunner(fake)
	defer restore()

	out, err := safeGetForBloc(context.Background(), "ocfp-lab-drgao", "secret/config/ocfp-lab-drgao/aws:region")
	require.NoError(t, err)

	assert.Equal(t, "us-east-1", strings.TrimSpace(string(out)))
}

// Every caller names a bloc, so a read without one has no target to pin
// to. It refuses rather than reading through the operator's current target.
func TestSafeGetForBloc_NoBlocRefuses(t *testing.T) {
	fake := newFakeRunner()
	fake.outputs["safe get secret/handoff:token"] = []byte("operator-target-value\n")

	restore := installFakeRunner(fake)
	defer restore()

	out, err := safeGetForBloc(context.Background(), "", "secret/handoff:token")
	require.ErrorIs(t, err, ErrBlocFlagOrEnvVarRequired)
	assert.Empty(t, out)
}

func TestRetrieveAWSRegionFromVault_UsesBlocTarget(t *testing.T) {
	isolateBlocState(t)

	fake := newFakeRunner()
	fake.outputs["safe -T ocfp-lab-drgao-inception get secret/config/ocfp-lab-drgao/aws:region"] = []byte("us-west-2\n")
	fake.outputs["safe get secret/config/ocfp-lab-drgao/aws:region"] = []byte("WRONG-BLOC-VALUE\n")

	restore := installFakeRunner(fake)
	defer restore()

	creds := &AWSCredentials{} //nolint:exhaustruct // only Region is under test

	err := retrieveAWSRegionFromVault(context.Background(), "ocfp-lab-drgao", creds)
	require.NoError(t, err)

	assert.Equal(t, "us-west-2", creds.Region)
}

// A migration record that cannot be read does not say which vault holds the
// bloc's secrets, so the read refuses and asks neither.
func TestSafeGetForBloc_RefusesARecordItCannotRead(t *testing.T) {
	isolateBlocState(t)
	require.NoError(t, os.MkdirAll(filepath.Join(config.StateHome(), "ocfp-lab-drgao", vault.MigratedMarkerName), 0o750))

	fake := newFakeRunner()
	fake.outputs["safe -T ocfp-lab-drgao-inception get secret/config/ocfp-lab-drgao/aws:region"] = []byte("eu-central-1\n")
	fake.outputs["safe -T ocfp-lab-drgao-mgmt get secret/config/ocfp-lab-drgao/aws:region"] = []byte("us-east-1\n")

	restore := installFakeRunner(fake)
	defer restore()

	out, err := safeGetForBloc(context.Background(), "ocfp-lab-drgao", "secret/config/ocfp-lab-drgao/aws:region")
	require.ErrorIs(t, err, vault.ErrMigratedMarkerUnreadable)
	assert.Empty(t, out)
}
