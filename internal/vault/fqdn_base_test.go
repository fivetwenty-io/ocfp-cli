package vault

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fqdnBaseFile = "blocs:\n  test-bloc:\n    provider: pve\n    fqdns:\n      base: seed.example.io\n"

// fqdnBaseFixture is a manager over an empty vault and a bloc config file
// that holds the bloc.
func fqdnBaseFixture(t *testing.T, body string) (*Manager, *writeLogSafe, string) {
	t.Helper()

	p := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(p, []byte(body), 0o600))

	cfg := fqdnPhaseConfig()
	cfg.Name = "test-bloc"
	cfg.SourcePath = p
	cfg.FQDNs = nil

	safe := newWriteLogSafe()

	return newReservedIPsScopeTestManager(cfg, safe), safe, p
}

func heldFQDNs(t *testing.T, m *Manager, plane string) map[string]interface{} {
	t.Helper()

	rec, err := m.safe.GetAll(NewPathBuilder(m.config, m.blocName).GetFQDNsPath(plane))
	if err != nil {
		return nil
	}

	return rec
}

func TestPopulateFQDNsFromBaseRecordsTheBaseAndPopulates(t *testing.T) {
	m, _, p := fqdnBaseFixture(t, fqdnBaseFile)

	var out bytes.Buffer

	require.NoError(t, m.populateFQDNsFromBase("new.example.io", &PopulateOptions{}, &out))

	for _, plane := range []string{MgmtEnvType, OCFEnvType} {
		rec := heldFQDNs(t, m, plane)
		assert.Equal(t, "new.example.io", rec["base"], plane)
	}

	assert.Equal(t, "shield.new.example.io", heldFQDNs(t, m, MgmtEnvType)["shield"])

	data, err := os.ReadFile(p) //nolint:gosec // the test's own file
	require.NoError(t, err)
	assert.Contains(t, string(data), "base: new.example.io")
	assert.NotContains(t, string(data), "seed.example.io")
}

func TestPopulateFQDNsFromBaseRefusesAnotherBase(t *testing.T) {
	m, safe, p := fqdnBaseFixture(t, fqdnBaseFile)

	require.NoError(t, m.populateFQDNsFromBase("old.example.io", &PopulateOptions{}, io.Discard))

	safe.sent = map[string]map[string]interface{}{}

	err := m.populateFQDNsFromBase("new.example.io", &PopulateOptions{}, io.Discard)
	require.ErrorIs(t, err, ErrFQDNBaseConflict)
	assert.Contains(t, err.Error(), "old.example.io")
	assert.Contains(t, err.Error(), "new.example.io")
	assert.Empty(t, safe.sent, "a refused run wrote to the vault")

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	assert.Contains(t, string(data), "base: old.example.io", "a refused run left the config on the old base")
}

func TestPopulateFQDNsFromBaseNamesABaseItInfersFromTheRecord(t *testing.T) {
	m, _, _ := fqdnBaseFixture(t, fqdnBaseFile)

	require.NoError(t, m.safe.SetMultiple(NewPathBuilder(m.config, "test-bloc").GetFQDNsPath(OCFEnvType),
		map[string]interface{}{"apps": "apps.held.example.io", "system": "system.held.example.io"}))

	err := m.populateFQDNsFromBase("new.example.io", &PopulateOptions{}, io.Discard)
	require.ErrorIs(t, err, ErrFQDNBaseConflict)
	assert.Contains(t, err.Error(), "held.example.io")
}

func TestPopulateFQDNsFromBaseSucceedsOnTheSameBaseWithoutChange(t *testing.T) {
	m, safe, p := fqdnBaseFixture(t, fqdnBaseFile)

	require.NoError(t, m.populateFQDNsFromBase("same.example.io", &PopulateOptions{}, io.Discard))

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	safe.sent = map[string]map[string]interface{}{}

	require.NoError(t, m.populateFQDNsFromBase("same.example.io", &PopulateOptions{}, io.Discard))
	assert.Empty(t, safe.sent, "the repeat wrote to the vault")

	again, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	assert.Equal(t, string(data), string(again))
}

func TestPopulateFQDNsFromBaseForceOverridesTheHeldBase(t *testing.T) {
	m, _, _ := fqdnBaseFixture(t, fqdnBaseFile)

	require.NoError(t, m.populateFQDNsFromBase("old.example.io", &PopulateOptions{}, io.Discard))
	require.NoError(t, m.populateFQDNsFromBase("new.example.io", &PopulateOptions{Force: true}, io.Discard))

	assert.Equal(t, "new.example.io", heldFQDNs(t, m, OCFEnvType)["base"])
}

func TestPopulateFQDNsFromBaseRefusesAMalformedBaseBeforeAnyWrite(t *testing.T) {
	m, safe, p := fqdnBaseFixture(t, fqdnBaseFile)

	err := m.populateFQDNsFromBase("Not A Domain", &PopulateOptions{}, io.Discard)
	require.ErrorIs(t, err, config.ErrInvalidFQDNBase)
	assert.Empty(t, safe.sent)

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	assert.Equal(t, fqdnBaseFile, string(data))
}

func TestPopulateFQDNsFromBaseDryRunWritesNothing(t *testing.T) {
	m, safe, p := fqdnBaseFixture(t, fqdnBaseFile)

	var out bytes.Buffer

	require.NoError(t, m.populateFQDNsFromBase("new.example.io", &PopulateOptions{DryRun: true}, &out))
	assert.Empty(t, safe.sent)
	assert.Contains(t, out.String(), "shield.new.example.io")

	data, _ := os.ReadFile(p) //nolint:gosec // the test's own file
	assert.Equal(t, fqdnBaseFile, string(data))
}
