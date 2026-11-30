package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mintCheckToken = "bloc-SECRET-token-4321"

const (
	mintVerifyKey = "GET /client/v4/user/tokens/verify"
	mintDetailKey = "GET /client/v4/user/tokens/tok-1"
	mintVerified  = `{"success":true,"result":{"id":"tok-1","status":"active"}}`
)

func mintDetail(policies string) string {
	return `{"success":true,"result":{"id":"tok-1","policies":[` + policies + `]}}`
}

const (
	mintAllowTokens = `{"effect":"allow","permission_groups":[{"id":"g-1","name":"API Tokens Write"}]}`
	mintAllowDNS    = `{"effect":"allow","permission_groups":[{"id":"g-2","name":"DNS Write"}]}`
	mintDenyTokens  = `{"effect":"deny","permission_groups":[{"id":"g-1","name":"API Tokens Write"}]}`
)

func TestCheckCanMintTokensAcceptsTheTokensPermission(t *testing.T) {
	t.Parallel()

	f := &fakeDoer{responses: map[string]string{
		mintVerifyKey: mintVerified,
		mintDetailKey: mintDetail(mintAllowDNS + "," + mintAllowTokens),
	}}

	require.NoError(t, NewClient(mintCheckToken, f).CheckCanMintTokens(context.Background()))
	assert.Len(t, f.requests, 2)
}

// TestCheckCanMintTokensNamesTheMissingPermission checks each way a token
// can lack the permission, and that every refusal names it as the
// dashboard shows it and never holds the token.
func TestCheckCanMintTokensNamesTheMissingPermission(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		responses map[string]string
		status    map[string]int
	}{
		"no such permission": {responses: map[string]string{
			mintVerifyKey: mintVerified, mintDetailKey: mintDetail(mintAllowDNS),
		}},
		"denied": {responses: map[string]string{
			mintVerifyKey: mintVerified, mintDetailKey: mintDetail(mintAllowTokens + "," + mintDenyTokens),
		}},
		"can't read its own record": {
			responses: map[string]string{
				mintVerifyKey: mintVerified,
				mintDetailKey: `{"success":false,"errors":[{"code":9109,"message":"Unauthorized ` + mintCheckToken + `"}]}`,
			},
			status: map[string]int{mintDetailKey: http.StatusForbidden},
		},
		"not active": {responses: map[string]string{
			mintVerifyKey: `{"success":true,"result":{"id":"tok-1","status":"disabled"}}`,
		}},
		"doesn't verify": {
			responses: map[string]string{
				mintVerifyKey: `{"success":false,"errors":[{"code":1000,"message":"Invalid API Token"}]}`,
			},
			status: map[string]int{mintVerifyKey: http.StatusUnauthorized},
		},
		"odd id": {responses: map[string]string{
			mintVerifyKey: `{"success":true,"result":{"id":"../accounts","status":"active"}}`,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeDoer{responses: tc.responses, status: tc.status}

			err := NewClient(mintCheckToken, f).CheckCanMintTokens(context.Background())
			require.Error(t, err)
			assert.Equal(t, CodeTokenCannotMint, CodeOf(err))
			assert.Contains(t, err.Error(), "User, API Tokens, Edit")
			assert.NotContains(t, err.Error(), mintCheckToken)
		})
	}
}

// failingDoer fails every call before it reaches Cloudflare.
type failingDoer struct{}

func (failingDoer) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("dial tcp: network is unreachable")
}

// TestCheckCanMintTokensKeepsANetworkFailureUncoded checks that a call
// that never reached Cloudflare doesn't claim a missing permission.
func TestCheckCanMintTokensKeepsANetworkFailureUncoded(t *testing.T) {
	t.Parallel()

	err := NewClient(mintCheckToken, failingDoer{}).CheckCanMintTokens(context.Background())
	require.Error(t, err)
	assert.Empty(t, CodeOf(err))
	assert.Contains(t, err.Error(), "network is unreachable")
	assert.NotContains(t, err.Error(), mintCheckToken)
}
