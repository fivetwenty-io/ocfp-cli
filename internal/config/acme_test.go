package config

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestACMEConfigYAMLKeys checks the keys an operator writes in the bloc's
// config, through the same YAML library the loader uses.
func TestACMEConfigYAMLKeys(t *testing.T) {
	t.Parallel()

	src := "acme:\n  enabled: true\n  accept_terms: true\n" +
		"  directory: https://acme-staging-v02.api.letsencrypt.org/directory\n"

	var parsed Config

	require.NoError(t, yaml.Unmarshal([]byte(src), &parsed))
	require.NotNil(t, parsed.ACME)
	assert.True(t, ACMEEnabled(parsed.ACME))
	require.NotNil(t, parsed.ACME.AcceptTerms)
	assert.True(t, *parsed.ACME.AcceptTerms)
	assert.Equal(t, "https://acme-staging-v02.api.letsencrypt.org/directory", parsed.ACME.Directory)
}

// TestACMEConfigAbsentKeysStayUnset checks that an absent accept_terms
// stays nil, because the bloc build asks at a terminal only when the key
// is absent, and that an absent section leaves nothing in the output.
func TestACMEConfigAbsentKeysStayUnset(t *testing.T) {
	t.Parallel()

	var parsed Config

	require.NoError(t, yaml.Unmarshal([]byte("acme:\n  enabled: true\n"), &parsed))
	require.NotNil(t, parsed.ACME)
	assert.Nil(t, parsed.ACME.AcceptTerms)
	assert.Empty(t, parsed.ACME.Directory)

	out, err := yaml.Marshal(&Config{Name: "lab"})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "acme")
}

// TestACMEEnabled checks that only an explicit enabled: true turns the
// section on.
func TestACMEEnabled(t *testing.T) {
	t.Parallel()

	yes, no := true, false

	assert.False(t, ACMEEnabled(nil))
	assert.False(t, ACMEEnabled(&ACMEConfig{}))
	assert.False(t, ACMEEnabled(&ACMEConfig{Enabled: &no}))
	assert.True(t, ACMEEnabled(&ACMEConfig{Enabled: &yes}))
}

// TestACMEConfigValidate covers each refusal, and checks that every
// refusal names the key it is about.
func TestACMEConfigValidate(t *testing.T) {
	t.Parallel()

	yes, no := true, false
	zone := &CloudflareConfig{Zone: "example.test"}

	tests := []struct {
		name    string
		acme    *ACMEConfig
		cf      *CloudflareConfig
		wantErr error
		wantKey string
	}{
		{"nil is valid", nil, nil, nil, ""},
		{"disabled needs no zone", &ACMEConfig{Enabled: &no, AcceptTerms: &yes}, nil, nil, ""},
		{"enabled with a zone", &ACMEConfig{Enabled: &yes}, zone, nil, ""},
		{"enabled with the staging directory",
			&ACMEConfig{Enabled: &yes, Directory: "https://acme-staging-v02.api.letsencrypt.org/directory"}, zone, nil, ""},
		{"enabled with no cloudflare section", &ACMEConfig{Enabled: &yes}, nil, ErrACMEZoneMissing, "cloudflare.zone"},
		{"enabled with a blank zone", &ACMEConfig{Enabled: &yes}, &CloudflareConfig{Zone: "  "}, ErrACMEZoneMissing, "cloudflare.zone"},
		{"plain http directory", &ACMEConfig{Enabled: &yes, Directory: "http://acme.test/directory"}, zone,
			ErrACMEDirectoryInvalid, "acme.directory"},
		{"directory with no host", &ACMEConfig{Enabled: &yes, Directory: "https:///directory"}, zone,
			ErrACMEDirectoryInvalid, "acme.directory"},
		{"directory that is not a url", &ACMEConfig{Enabled: &yes, Directory: "acme directory"}, zone,
			ErrACMEDirectoryInvalid, "acme.directory"},
		{"directory with a user", &ACMEConfig{Enabled: &yes, Directory: "https://user:pw@acme.test/directory"}, zone,
			ErrACMEDirectoryInvalid, "acme.directory"},
		{"directory checked even when disabled", &ACMEConfig{Enabled: &no, Directory: "ftp://acme.test"}, nil,
			ErrACMEDirectoryInvalid, "acme.directory"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.acme.Validate(tt.cf)
			if tt.wantErr == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, tt.wantErr)
			assert.Contains(t, err.Error(), tt.wantKey)
			assert.NotContains(t, err.Error(), "pw@", "a refusal names the key, never the value")
		})
	}
}

// TestACMEConfigHasNoZoneID checks that no field of the section can hold a
// zone id, because the id comes only from the Cloudflare API, resolved
// from the zone's name. A hand-typed id was wrong in the lab.
func TestACMEConfigHasNoZoneID(t *testing.T) {
	t.Parallel()

	for _, typ := range []reflect.Type{reflect.TypeFor[ACMEConfig](), reflect.TypeFor[CloudflareConfig]()} {
		for i := range typ.NumField() {
			field := typ.Field(i)
			assert.NotContains(t, strings.ToLower(field.Name), "zoneid", "%s.%s", typ.Name(), field.Name)
			assert.NotContains(t, field.Tag.Get("yaml"), "zone_id", "%s.%s", typ.Name(), field.Name)
		}
	}
}

// TestValidateRefusesACMEWithoutAZone checks that the bloc's validation
// runs the section's checks.
func TestValidateRefusesACMEWithoutAZone(t *testing.T) {
	t.Parallel()

	yes := true

	cfg := minimalPVEConfig("root@pam!ocfp-bosh=abc123", "secret-uuid", "", "")
	cfg.ACME = &ACMEConfig{Enabled: &yes, AcceptTerms: &yes}
	require.ErrorIs(t, validate(cfg), ErrACMEZoneMissing)

	cfg.Cloudflare = &CloudflareConfig{Zone: "example.test"}
	require.NoError(t, validate(cfg))
}

// TestACMEFilesNeverNameTheManagingSystem searches the section's files
// for the managing system's name, which the open CLI never uses. The
// name is spelled from code points so that this file never holds it.
func TestACMEFilesNeverNameTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})

	for _, path := range []string{"acme.go", "acme_test.go"} {
		b, err := os.ReadFile(path)
		require.NoError(t, err, path)
		assert.NotContains(t, strings.ToLower(string(b)), name, "%s holds the managing system's name", path)
	}
}
