package commands

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/cloudflare"
)

const (
	dnsVerifyKey = "GET api.cloudflare.com/client/v4/user/tokens/verify"
	dnsTraceKey  = "GET api.cloudflare.com/cdn-cgi/trace"
	dnsCreateKey = "POST api.cloudflare.com/client/v4/user/tokens"
)

// TestPopulateDNSChallengeChecksTheBlocTokenFirst checks that the bloc's
// token is checked before the egress range is read and before any token
// is asked for, and with the bloc's own token.
func TestPopulateDNSChallengeChecksTheBlocTokenFirst(t *testing.T) {
	t.Parallel()

	store, net := newDNSFakeVault(), newDNSFakeNet()

	_, err := runDNS(t, store, net, dnsTestConfig(), false)
	require.NoError(t, err)

	verify := slices.Index(net.requests, dnsVerifyKey)
	require.GreaterOrEqual(t, verify, 0)
	assert.Less(t, verify, slices.Index(net.requests, dnsTraceKey))
	assert.Less(t, verify, slices.Index(net.requests, dnsCreateKey))
	assert.Equal(t, []string{dnsBlocToken}, net.tokensFor(dnsVerifyKey))
}

// TestPopulateDNSChallengeAsksWhenTheBlocTokenCannotMint checks the acme
// bloc whose token lacks the permission: nothing is minted and no trace
// call goes out, the reason names the permission as the dashboard shows
// it, and the pasted token is checked and stored.
func TestPopulateDNSChallengeAsksWhenTheBlocTokenCannotMint(t *testing.T) {
	t.Parallel()

	store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
	net.cannotMint = true
	term := &dnsTerminal{answer: dnsPastedToken}

	out, err := runDNSWith(t, store, cfg, false, term.deps(net))
	require.NoError(t, err)

	assert.Equal(t, 1, term.reads)
	assert.Zero(t, net.count(dnsTraceKey))
	assert.Zero(t, net.count(dnsCreateKey))
	assert.Contains(t, out, "User, API Tokens, Edit")
	assert.Equal(t, dnsPastedToken, store.data[dnsTestPath]["token"])
	assert.Equal(t, "zone-abc", store.data[dnsACMELeaf]["zone_id"])
	assertNoPastedToken(t, out)
}

// TestPopulateDNSChallengeNamesTheMissingPermission checks the two
// refusals: an acme bloc with no terminal is told what to do and which
// permission is missing, and a bloc with no acme section gets the
// permission's own code. Neither mints.
func TestPopulateDNSChallengeNamesTheMissingPermission(t *testing.T) {
	t.Parallel()

	t.Run("acme with no terminal", func(t *testing.T) {
		t.Parallel()

		store, net := newDNSFakeVault(), newDNSFakeNet()
		net.cannotMint = true

		out, err := runDNS(t, store, net, dnsACMEConfig(), false)
		require.Error(t, err)
		assert.Equal(t, codeDNSChallengeTokenNeeded, cloudflare.CodeOf(err))
		assert.Contains(t, out, "User, API Tokens, Edit")
		assert.Zero(t, net.count(dnsCreateKey))
		assertNoSecrets(t, out, err.Error())
	})

	t.Run("no acme section", func(t *testing.T) {
		t.Parallel()

		store, net := newDNSFakeVault(), newDNSFakeNet()
		net.cannotMint = true

		out, err := runDNS(t, store, net, dnsTestConfig(), false)
		require.Error(t, err)
		assert.Equal(t, cloudflare.CodeTokenCannotMint, cloudflare.CodeOf(err))
		assert.Contains(t, err.Error(), "User, API Tokens, Edit")
		assert.Zero(t, net.count(dnsTraceKey))
		assert.Zero(t, net.count(dnsCreateKey))
		assert.NotContains(t, store.data, dnsTestPath)
		assertNoSecrets(t, out, err.Error())
	})
}
