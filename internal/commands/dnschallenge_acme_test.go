package commands

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/cloudflare"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// dnsACMEConfig is the test bloc with its acme section on and the terms
// accepted, and with the tunnel's Cloudflare setting explicitly off.
func dnsACMEConfig() *config.Config {
	yes, no := true, false

	cfg := dnsTestConfig()
	cfg.Cloudflare.Enabled = &no
	cfg.EgressRanges = []string{"203.0.113.7/32"}
	cfg.ACME = &config.ACMEConfig{Enabled: &yes, AcceptTerms: &yes}

	return cfg
}

// TestPopulateDNSChallengeRecordsTheZone checks the minting route with the
// acme section on: the id comes from the zone's name, the new token lists
// the zone's records before the leaf is written, and the leaf names the
// token's location but never holds it. The tunnel's Cloudflare setting is
// off, which must not stop the token.
func TestPopulateDNSChallengeRecordsTheZone(t *testing.T) {
	t.Parallel()

	store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()

	out, err := runDNS(t, store, net, cfg, false)
	require.NoError(t, err)

	assert.Equal(t, 1, net.count("POST api.cloudflare.com/client/v4/user/tokens"))
	assert.Equal(t, dnsTestSecret, store.data[dnsTestPath]["token"])
	assert.Equal(t, []string{dnsTestSecret}, net.tokensFor(dnsRecordsKey), "the check runs with the new token")

	assert.Equal(t, map[string]interface{}{
		"source":        "acme",
		"provider":      "cloudflare",
		"zone":          "example.test",
		"zone_id":       "zone-abc",
		"credential":    dnsTestPath + ":token",
		"terms_consent": "accept",
	}, store.data[dnsACMELeaf])

	assert.Contains(t, out, dnsACMELeaf)
	assert.Contains(t, out, "zone-abc")
	assertNoSecrets(t, out)
}

// TestPopulateDNSChallengeRecordsTheZoneForAStoredToken checks the lab's
// case: a token stored before the acme section existed. No second token
// is made, the bloc's token resolves the id, the stored token proves it,
// and a rerun writes nothing more.
func TestPopulateDNSChallengeRecordsTheZoneForAStoredToken(t *testing.T) {
	t.Parallel()

	store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
	store.data[dnsTestPath] = map[string]interface{}{"token": "operator-made-token"}

	out, err := runDNS(t, store, net, cfg, false)
	require.NoError(t, err)

	assert.Zero(t, net.count("POST api.cloudflare.com/client/v4/user/tokens"))
	assert.Equal(t, []string{dnsBlocToken}, net.tokensFor("GET api.cloudflare.com/client/v4/zones"))
	assert.Equal(t, []string{"operator-made-token"}, net.tokensFor(dnsRecordsKey))
	assert.Equal(t, "zone-abc", store.data[dnsACMELeaf]["zone_id"])
	assert.NotContains(t, out, "operator-made-token")

	again, err := runDNS(t, store, net, cfg, false)
	require.NoError(t, err)
	assert.Contains(t, again, "already names zone")
}

// TestPopulateDNSChallengeResolvesWithTheStoredToken checks that a bloc
// whose own token can't be read resolves the id with the stored token's
// own zone list, by name.
func TestPopulateDNSChallengeResolvesWithTheStoredToken(t *testing.T) {
	t.Parallel()

	store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
	cfg.Cloudflare.APITokenVaultPath = "secret/config/lab/missing:api_token"
	store.data[dnsTestPath] = map[string]interface{}{"token": "operator-made-token"}

	_, err := runDNS(t, store, net, cfg, false)
	require.NoError(t, err)

	assert.Equal(t, []string{"operator-made-token"}, net.tokensFor("GET api.cloudflare.com/client/v4/zones"))
	assert.Equal(t, "zone-abc", store.data[dnsACMELeaf]["zone_id"])
}

// TestPopulateDNSChallengeRefusesAZoneCloudflareDoesNotKnow checks that
// 9109 is refused with the zone's own code, which blames the zone and not
// the token, and that the leaf isn't written.
func TestPopulateDNSChallengeRefusesAZoneCloudflareDoesNotKnow(t *testing.T) {
	t.Parallel()

	store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
	net.records = func() (int, string) {
		return http.StatusBadRequest, `{"success":false,"errors":[{"code":9109,"message":"Invalid zone identifier"}]}`
	}

	out, err := runDNS(t, store, net, cfg, false)
	require.Error(t, err)
	assert.Equal(t, cloudflare.CodeZoneInvalid, cloudflare.CodeOf(err))
	assert.Contains(t, err.Error(), "the zone is wrong, not the token")
	assert.NotContains(t, store.data, dnsACMELeaf)
	assertNoSecrets(t, out, err.Error())
}

// TestPopulateDNSChallengeRefusesATokenThatCannotReadTheZone checks that
// any other listing failure blames the token.
func TestPopulateDNSChallengeRefusesATokenThatCannotReadTheZone(t *testing.T) {
	t.Parallel()

	store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
	net.records = func() (int, string) {
		return http.StatusForbidden, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`
	}

	_, err := runDNS(t, store, net, cfg, false)
	require.Error(t, err)
	assert.Equal(t, cloudflare.CodeRecordsRefused, cloudflare.CodeOf(err))
	assert.NotContains(t, store.data, dnsACMELeaf)
}

// TestPopulateDNSChallengeWithoutACMEWritesNoLeaf checks that a bloc with
// no acme section gets its token as before and no acme leaf.
func TestPopulateDNSChallengeWithoutACMEWritesNoLeaf(t *testing.T) {
	t.Parallel()

	store, net := newDNSFakeVault(), newDNSFakeNet()

	_, err := runDNS(t, store, net, dnsTestConfig(), false)
	require.NoError(t, err)

	assert.Equal(t, dnsTestSecret, store.data[dnsTestPath]["token"])
	assert.NotContains(t, store.data, dnsACMELeaf)
	assert.Zero(t, net.count(dnsRecordsKey))
}

// TestPopulateDNSChallengeACMEDryRunTouchesNothing checks that a dry run
// with the acme section on says it would record the zone, and makes no
// call and no write, whether or not a token is stored.
func TestPopulateDNSChallengeACMEDryRunTouchesNothing(t *testing.T) {
	t.Parallel()

	for name, stored := range map[string]bool{"no token yet": false, "a stored token": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store, net := newDNSFakeVault(), newDNSFakeNet()
			if stored {
				store.data[dnsTestPath] = map[string]interface{}{"token": "operator-made-token"}
			}

			out, err := runDNS(t, store, net, dnsACMEConfig(), true)
			require.NoError(t, err)

			assert.Empty(t, net.requests)
			assert.NotContains(t, store.data, dnsACMELeaf)
			assert.Contains(t, out, "DRY RUN")
			assert.Contains(t, out, dnsACMELeaf)
		})
	}
}
