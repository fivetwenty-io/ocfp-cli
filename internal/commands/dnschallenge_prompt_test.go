package commands

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/cloudflare"
)

// dnsPastedToken is what the operator pastes at the hidden prompt.
const dnsPastedToken = "pasted-SECRET-token-5555"

// dnsTerminal is a fake terminal that answers the hidden prompt and counts
// the reads.
type dnsTerminal struct {
	answer string
	err    error
	reads  int
}

func (d *dnsTerminal) deps(net *dnsFakeNet) dnsChallengeDeps {
	return dnsChallengeDeps{
		doer:          net,
		stdinTerminal: func() bool { return true },
		readHidden: func() ([]byte, error) {
			d.reads++

			return []byte(d.answer), d.err
		},
	}
}

func assertNoPastedToken(t *testing.T, texts ...string) {
	t.Helper()

	assertNoSecrets(t, texts...)

	for _, s := range texts {
		assert.NotContains(t, s, dnsPastedToken)
	}
}

// TestPopulateDNSChallengeAsksWhenTheBlocTokenIsUnreadable checks the
// fallback for a bloc whose own token can't be read: the warning about
// the token's scope comes first, the pasted token's own zone list gives
// the id, the token is checked against the zone before it is stored, and
// nothing is minted.
func TestPopulateDNSChallengeAsksWhenTheBlocTokenIsUnreadable(t *testing.T) {
	t.Parallel()

	store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
	cfg.Cloudflare.APITokenVaultPath = "secret/config/lab/missing:api_token"
	term := &dnsTerminal{answer: "  " + dnsPastedToken + "\n"}

	out, err := runDNSWith(t, store, cfg, false, term.deps(net))
	require.NoError(t, err)

	assert.Equal(t, 1, term.reads)
	assert.Zero(t, net.count("POST api.cloudflare.com/client/v4/user/tokens"))
	assert.Equal(t, []string{dnsPastedToken}, net.tokensFor("GET api.cloudflare.com/client/v4/zones"))
	assert.Equal(t, []string{dnsPastedToken, dnsPastedToken}, net.tokensFor(dnsRecordsKey),
		"the records check and the probe's listing both run with the pasted token")
	assert.Equal(t, dnsPastedToken, store.data[dnsTestPath]["token"], "the pasted token is stored trimmed")
	assert.Equal(t, "zone-abc", store.data[dnsACMELeaf]["zone_id"])
	assert.Equal(t, dnsTestPath+":token", store.data[dnsACMELeaf]["credential"])

	assert.Contains(t, out, "can't check that the token can do nothing more")
	assert.Contains(t, out, "Zone DNS Edit")
	assert.Less(t, strings.Index(out, "can't check"), strings.Index(out, "(input hidden)"), "the warning comes before the prompt")
	assertNoPastedToken(t, out)
}

// TestPopulateDNSChallengeAsksWhenCloudflareRefuses checks the fallback
// when the bloc's token may not create tokens.
func TestPopulateDNSChallengeAsksWhenCloudflareRefuses(t *testing.T) {
	t.Parallel()

	store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
	net.createErr = true
	term := &dnsTerminal{answer: dnsPastedToken}

	out, err := runDNSWith(t, store, cfg, false, term.deps(net))
	require.NoError(t, err)

	assert.Equal(t, 1, term.reads)
	assert.Equal(t, []string{dnsPastedToken, dnsPastedToken}, net.tokensFor(dnsRecordsKey),
		"the records check and the probe's listing both run with the pasted token")
	assert.Equal(t, dnsPastedToken, store.data[dnsTestPath]["token"])
	assert.Equal(t, "zone-abc", store.data[dnsACMELeaf]["zone_id"])
	assert.Contains(t, out, "Cloudflare wouldn't make the DNS challenge token")
	assertNoPastedToken(t, out)
}

// TestPopulateDNSChallengeRefusesWithNoTerminal checks that with no
// terminal the step prints what to do, with no vault command to type, and
// refuses with a code, for both reasons minting can fail.
func TestPopulateDNSChallengeRefusesWithNoTerminal(t *testing.T) {
	t.Parallel()

	for name, setUp := range map[string]func(*dnsFakeNet, *dnsFakeVault){
		"unreadable bloc token": func(_ *dnsFakeNet, store *dnsFakeVault) {
			delete(store.data, "secret/config/lab/cloudflare")
		},
		"cloudflare refuses": func(net *dnsFakeNet, _ *dnsFakeVault) { net.createErr = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store, net := newDNSFakeVault(), newDNSFakeNet()
			setUp(net, store)

			out, err := runDNS(t, store, net, dnsACMEConfig(), false)
			require.Error(t, err)

			assert.Equal(t, codeDNSChallengeTokenNeeded, cloudflare.CodeOf(err))
			assert.Contains(t, out, "Zone DNS Edit")
			assert.Contains(t, out, "example.test")
			assert.Contains(t, out, "on a terminal")
			assert.Contains(t, out, dnsTestPath)
			assert.NotContains(t, out, "safe ")
			assert.NotContains(t, store.data, dnsTestPath)
			assert.NotContains(t, store.data, dnsACMELeaf)
			assertNoSecrets(t, out, err.Error())
		})
	}
}

// TestPopulateDNSChallengeRefusesABadPaste checks that an empty paste, a
// failed read, and a token for the wrong zone each store nothing, and
// that a wrong zone keeps its own code.
func TestPopulateDNSChallengeRefusesABadPaste(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		term    *dnsTerminal
		records func() (int, string)
		code    string
	}{
		"empty":      {term: &dnsTerminal{answer: "  \n"}, code: codeDNSChallengeTokenNeeded},
		"read fails": {term: &dnsTerminal{err: errors.New("interrupted")}},
		"wrong zone": {
			term: &dnsTerminal{answer: dnsPastedToken},
			records: func() (int, string) {
				return http.StatusBadRequest, `{"success":false,"errors":[{"code":9109,"message":"Invalid zone identifier"}]}`
			},
			code: cloudflare.CodeZoneInvalid,
		},
		"token can't read the zone": {
			term: &dnsTerminal{answer: dnsPastedToken},
			records: func() (int, string) {
				return http.StatusForbidden, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`
			},
			code: cloudflare.CodeRecordsRefused,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
			cfg.Cloudflare.APITokenVaultPath = "secret/config/lab/missing:api_token"

			if tc.records != nil {
				net.records = tc.records
			}

			out, err := runDNSWith(t, store, cfg, false, tc.term.deps(net))
			require.Error(t, err)

			if tc.code != "" {
				assert.Equal(t, tc.code, cloudflare.CodeOf(err))
			}

			assert.NotContains(t, store.data, dnsTestPath, "a token that wasn't checked is never stored")
			assert.NotContains(t, store.data, dnsACMELeaf)
			assertNoPastedToken(t, out, err.Error())
		})
	}
}

// TestPopulateDNSChallengeWithoutACMENeverAsks checks that a bloc with no
// acme section never asks for a token, even at a terminal, and keeps the
// old outcome for each reason minting fails.
func TestPopulateDNSChallengeWithoutACMENeverAsks(t *testing.T) {
	t.Parallel()

	t.Run("unreadable bloc token", func(t *testing.T) {
		t.Parallel()

		store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsTestConfig()
		cfg.Cloudflare.APITokenVaultPath = "secret/config/lab/missing:api_token"
		term := &dnsTerminal{answer: dnsPastedToken}

		out, err := runDNSWith(t, store, cfg, false, term.deps(net))
		require.NoError(t, err)
		assert.Zero(t, term.reads)
		assert.Empty(t, net.requests)
		assert.NotContains(t, out, "safe ")
	})

	t.Run("cloudflare refuses", func(t *testing.T) {
		t.Parallel()

		store, net := newDNSFakeVault(), newDNSFakeNet()
		net.createErr = true
		term := &dnsTerminal{answer: dnsPastedToken}

		_, err := runDNSWith(t, store, dnsTestConfig(), false, term.deps(net))
		require.Error(t, err)
		assert.Equal(t, cloudflare.CodeTokenRefused, cloudflare.CodeOf(err))
		assert.Zero(t, term.reads)
	})
}
