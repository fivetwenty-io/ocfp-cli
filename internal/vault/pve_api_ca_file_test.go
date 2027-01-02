package vault

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/cafile"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
)

const cpiRecord = "secret/config/test-bloc/mgmt/cpi/pve"

func TestConfigureCPI_APICAFileDecidesWhatTheCPIVerifies(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		verify bool
		file   string
		record any
		want   string
		says   string
	}{
		"no record":                  {true, "/etc/pve-ca.pem", nil, "false", "doesn't verify"},
		"a record that says false":   {true, "/etc/pve-ca.pem", "false", "false", "doesn't verify"},
		"a record that says true":    {true, "/etc/pve-ca.pem", "true", "true", "goes on verifying"},
		"a record with a plain true": {true, "/etc/pve-ca.pem", true, "true", "goes on verifying"},
		"a record in another form":   {true, "/etc/pve-ca.pem", "maybe", "false", "doesn't verify"},

		// Without the key, or without verifying, nothing changes.
		"no file, and a false record": {true, "", "false", "true", ""},
		"no file, and no record":      {true, "", nil, "true", ""},
		"not verified, a true record": {false, "/etc/pve-ca.pem", "true", "false", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			safe := newFakeSafe()
			if c.record != nil {
				safe.data[cpiRecord] = map[string]any{"verify_ssl": c.record}
			}

			cfg := stemcellTestConfig()
			cfg.StemcellStorage, cfg.VerifySSL, cfg.APICAFile = "local", c.verify, c.file
			p := newTestPVEProviderWithFakeSafe(cfg, safe)

			_, says, err := p.cpiVerifySSL(cpiRecord)
			require.NoError(t, err)

			if c.says == "" {
				assert.Empty(t, says)
			} else {
				assert.Contains(t, says, c.says)
			}

			require.NoError(t, p.configureCPI(MgmtEnvType))
			assert.Equal(t, c.want, safe.data[cpiRecord]["verify_ssl"])

			for key, value := range safe.data[cpiRecord] {
				if s, ok := value.(string); ok {
					assert.NotContains(t, s, "pve-ca.pem", "the record got the file in %s", key)
				}
			}
		})
	}
}

func TestConfigureCPI_StopsWhenItCantReadWhatTheCPIVerifies(t *testing.T) {
	t.Parallel()

	safe := newFakeSafe()
	safe.failOnRead = errors.New("permission denied") //nolint:err113 // a test error

	cfg := stemcellTestConfig()
	cfg.StemcellStorage, cfg.VerifySSL, cfg.APICAFile = "local", true, "/etc/pve-ca.pem"

	require.Error(t, newTestPVEProviderWithFakeSafe(cfg, safe).configureCPI(MgmtEnvType))
	assert.Empty(t, safe.data, "it wrote a record that may turn verifying off")
}

func TestStemcellPoolLookupUsesTheCAFile(t *testing.T) {
	t.Parallel()

	var got pvepool.Conn

	cfg := stemcellTestConfig()
	cfg.VerifySSL, cfg.APICAFile = true, "/etc/pve-ca.pem"
	p := newTestPVEProvider(cfg, &awsMockSafe{})
	p.stemcellPools = func(c pvepool.Conn, _ string) ([]pvepool.Pool, error) {
		got = c

		return nil, cafile.Check("/nowhere/pve-ca.pem")
	}

	_, why := p.discoverStemcellPool("pve01", "")

	if got.CAFile != "/etc/pve-ca.pem" || !got.VerifySSL {
		t.Errorf("the lookup was made with %+v", got.Redacted())
	}

	if !strings.Contains(why, "/nowhere/pve-ca.pem") {
		t.Errorf("the reason doesn't name the file: %q", why)
	}
}
