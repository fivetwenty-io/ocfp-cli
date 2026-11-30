package cloudflare

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const zoneCheckToken = "challenge-SECRET-token-1234"

const zoneCheckPath = "GET /client/v4/zones/zone-abc/dns_records"

func TestCheckZoneRecordsAcceptsAListing(t *testing.T) {
	t.Parallel()

	f := &fakeDoer{responses: map[string]string{zoneCheckPath: `{"success":true,"result":[]}`}}

	require.NoError(t, NewClient(zoneCheckToken, f).CheckZoneRecords(context.Background(), "zone-abc"))
	require.Len(t, f.seen, 1)
	assert.Equal(t, "1", f.seen[0].URL.Query().Get("per_page"))
	assert.Equal(t, "Bearer "+zoneCheckToken, f.seen[0].Header.Get("Authorization"), "the check runs with the challenge token")
}

// TestCheckZoneRecordsTellsAWrongZoneFromARefusedToken checks that 9109,
// "Invalid zone identifier", gets its own code that blames the zone, as
// do the no-route answer and a 404, and that any other failure blames the
// token. No refusal holds the token, even when the answer echoes it.
func TestCheckZoneRecordsTellsAWrongZoneFromARefusedToken(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		status int
		body   string
		code   string
	}{
		"9109": {http.StatusBadRequest,
			`{"success":false,"errors":[{"code":9109,"message":"Invalid zone identifier ` + zoneCheckToken + `"}]}`,
			CodeZoneInvalid},
		"9109 under 403": {http.StatusForbidden, `{"success":false,"errors":[{"code":9109,"message":"Invalid zone identifier"}]}`,
			CodeZoneInvalid},
		"no route": {http.StatusBadRequest, `{"success":false,"errors":[{"code":7003,"message":"Could not route"}]}`,
			CodeZoneInvalid},
		"404": {http.StatusNotFound, ``, CodeZoneInvalid},
		"auth error": {http.StatusForbidden,
			`{"success":false,"errors":[{"code":10000,"message":"Authentication error ` + zoneCheckToken + `"}]}`,
			CodeRecordsRefused},
		"success false": {http.StatusOK, `{"success":false,"errors":[]}`, CodeRecordsRefused},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeDoer{
				responses: map[string]string{zoneCheckPath: tc.body},
				status:    map[string]int{zoneCheckPath: tc.status},
			}

			err := NewClient(zoneCheckToken, f).CheckZoneRecords(context.Background(), "zone-abc")
			require.Error(t, err)
			assert.Equal(t, tc.code, CodeOf(err))
			assert.NotContains(t, err.Error(), zoneCheckToken)
			assert.Contains(t, err.Error(), "zone-abc")

			if tc.code == CodeZoneInvalid {
				assert.Contains(t, err.Error(), "the zone is wrong, not the token")
			}
		})
	}
}

func TestCheckZoneRecordsRefusesAnIDThatIsNotPlain(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"", "zone/../x", "zone abc", "zone?x=1"} {
		f := &fakeDoer{}

		err := NewClient(zoneCheckToken, f).CheckZoneRecords(context.Background(), id)
		assert.Equal(t, CodeZoneInvalid, CodeOf(err), id)
		assert.Empty(t, f.seen, "an id that isn't plain makes no call")
	}
}

// TestAPIErrorKeepsTheTextAndCarriesTheCodes checks that a failed answer
// reads as before and now also carries Cloudflare's codes.
func TestAPIErrorKeepsTheTextAndCarriesTheCodes(t *testing.T) {
	t.Parallel()

	body := `{"success":false,"errors":[{"code":9109,"message":"x"},{"message":"no code"},{"code":7003}]}`
	f := &fakeDoer{
		responses: map[string]string{"GET /client/v4/zones": body},
		status:    map[string]int{"GET /client/v4/zones": http.StatusBadRequest},
	}

	_, _, err := NewClient("t", f).ResolveAccountAndZone(context.Background(), "example.test")

	var apiErr *APIError

	require.True(t, errors.As(err, &apiErr))
	assert.Equal(t, http.StatusBadRequest, apiErr.Status)
	assert.Equal(t, []int{9109, 7003}, apiErr.Codes)
	assert.True(t, apiErr.HasCode(9109))
	assert.False(t, apiErr.HasCode(10000))
	assert.Contains(t, err.Error(), "GET /zones?name=example.test: status 400: "+body)
}
