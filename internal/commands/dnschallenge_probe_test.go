package commands

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/cloudflare"
)

// TestPopulateDNSChallengeProvesAPastedTokenCanEdit checks that a pasted
// token writes one TXT record at the probe's name and removes it by id,
// with the pasted token, before the token is stored.
func TestPopulateDNSChallengeProvesAPastedTokenCanEdit(t *testing.T) {
	t.Parallel()

	store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
	net.createErr = true
	term := &dnsTerminal{answer: dnsPastedToken}

	out, err := runDNSWith(t, store, cfg, false, term.deps(net))
	require.NoError(t, err)

	assert.Equal(t, []string{dnsPastedToken}, net.tokensFor(dnsProbeCreateKey))
	assert.Equal(t, []string{dnsPastedToken}, net.tokensFor(dnsProbeDeleteKey))

	var posted map[string]any

	require.NoError(t, json.Unmarshal(net.bodies[dnsProbeCreateKey], &posted))
	assert.Equal(t, "TXT", posted["type"])
	assert.Equal(t, "_ocfp-dns-check.example.test", posted["name"])
	assert.Equal(t, dnsPastedToken, store.data[dnsTestPath]["token"])
	assert.Contains(t, out, "_ocfp-dns-check.example.test")
	assertNoPastedToken(t, out)
}

// TestPopulateDNSChallengeStoresNoTokenThatFailsTheProbe checks that a
// probe refusal stores nothing and keeps its code, that a record by the
// probe's name is never written over or removed, and that a record left
// behind is named by its id.
func TestPopulateDNSChallengeStoresNoTokenThatFailsTheProbe(t *testing.T) {
	t.Parallel()

	refused := func() (int, string) {
		return http.StatusForbidden, `{"success":false,"errors":[{"code":10000,"message":"Authentication error ` + dnsPastedToken + `"}]}`
	}

	for name, tc := range map[string]struct {
		setUp   func(*dnsFakeNet)
		code    string
		mention string
		writes  int
		deletes int
	}{
		"a record already holds the name": {
			setUp: func(n *dnsFakeNet) {
				n.txt = func() (int, string) {
					return http.StatusOK, `{"success":true,"result":[{"id":"rec-old","type":"TXT","content":"x"}]}`
				}
			},
			code: cloudflare.CodeProbeExists, mention: "rec-old",
		},
		"the write is refused": {
			setUp: func(n *dnsFakeNet) { n.probeCreate = refused },
			code:  cloudflare.CodeEditRefused, mention: "DNS edit", writes: 1,
		},
		"the record can't be removed": {
			setUp: func(n *dnsFakeNet) { n.probeDelete = refused },
			code:  cloudflare.CodeProbeLeft, mention: "probe-1", writes: 1, deletes: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			store, net, cfg := newDNSFakeVault(), newDNSFakeNet(), dnsACMEConfig()
			net.createErr = true
			tc.setUp(net)
			term := &dnsTerminal{answer: dnsPastedToken}

			out, err := runDNSWith(t, store, cfg, false, term.deps(net))
			require.Error(t, err)

			assert.Equal(t, tc.code, cloudflare.CodeOf(err))
			assert.Contains(t, err.Error(), tc.mention)
			assert.Equal(t, tc.writes, net.count(dnsProbeCreateKey))
			assert.Equal(t, tc.deletes, net.count(dnsProbeDeleteKey))
			assert.NotContains(t, store.data, dnsTestPath)
			assert.NotContains(t, store.data, dnsACMELeaf)
			assertNoPastedToken(t, out, err.Error())
		})
	}
}

// TestPopulateDNSChallengeProbesOnlyAPastedToken checks that a minted
// token and a stored token get no probe.
func TestPopulateDNSChallengeProbesOnlyAPastedToken(t *testing.T) {
	t.Parallel()

	store, net := newDNSFakeVault(), newDNSFakeNet()

	_, err := runDNS(t, store, net, dnsACMEConfig(), false)
	require.NoError(t, err)
	require.Contains(t, store.data, dnsTestPath, "the token was minted")

	_, err = runDNS(t, store, net, dnsACMEConfig(), false)
	require.NoError(t, err)

	assert.Zero(t, net.count(dnsProbeCreateKey))
	assert.Zero(t, net.count(dnsProbeDeleteKey))
}
