package cloudflare

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	probeZone    = "example.com"
	probeRecords = "/client/v4/zones/zone-abc/dns_records"
)

// probeDoer answers each request through answer, which sees the request
// and its body, and records every request it sees in order.
type probeDoer struct {
	answer func(req *http.Request, body map[string]any) (int, string)
	seen   []string
	auth   []string
	value  string
}

func (p *probeDoer) Do(req *http.Request) (*http.Response, error) {
	p.seen = append(p.seen, req.Method+" "+req.URL.Path)
	p.auth = append(p.auth, req.Header.Get("Authorization"))

	var body map[string]any

	if req.Body != nil {
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &body)

		if v, ok := body["content"].(string); ok {
			p.value = v
		}
	}

	status, out := p.answer(req, body)

	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(out)), Header: make(http.Header)}, nil
}

// probeAnswers is the happy zone: no probe record at first, a write that
// returns id rec-1, and a delete that succeeds. Each override replaces
// the answer for one method.
func probeAnswers(over map[string]func(p *probeDoer, req *http.Request) (int, string)) *probeDoer {
	p := &probeDoer{}
	p.answer = func(req *http.Request, _ map[string]any) (int, string) {
		if f, ok := over[req.Method]; ok {
			return f(p, req)
		}

		switch req.Method {
		case http.MethodGet:
			return http.StatusOK, `{"success":true,"result":[]}`
		case http.MethodPost:
			return http.StatusOK, `{"success":true,"result":{"id":"rec-1","type":"TXT"}}`
		case http.MethodDelete:
			return http.StatusOK, `{"success":true,"result":{"id":"rec-1"}}`
		}

		return http.StatusTeapot, ``
	}

	return p
}

func probe(t *testing.T, p *probeDoer) error {
	t.Helper()

	err := NewClient(zoneCheckToken, p).ProbeZoneEdit(context.Background(), "zone-abc", probeZone)
	if err != nil {
		assert.NotContains(t, err.Error(), zoneCheckToken, "no refusal holds the token")
	}

	return err
}

func TestProbeZoneEditWritesAndDeletesOneTXTRecord(t *testing.T) {
	t.Parallel()

	var listed []string

	var posted map[string]any

	p := probeAnswers(nil)
	inner := p.answer
	p.answer = func(req *http.Request, body map[string]any) (int, string) {
		if req.Method == http.MethodGet {
			listed = append(listed, req.URL.Query().Get("type")+" "+req.URL.Query().Get("name"))
		}

		if req.Method == http.MethodPost {
			posted = body
		}

		return inner(req, body)
	}

	require.NoError(t, probe(t, p))
	assert.Equal(t, []string{
		"GET " + probeRecords, "POST " + probeRecords, "DELETE " + probeRecords + "/rec-1",
	}, p.seen)
	assert.Equal(t, []string{"TXT _ocfp-dns-check.example.com"}, listed)
	assert.Equal(t, "TXT", posted["type"])
	assert.Equal(t, "_ocfp-dns-check.example.com", posted["name"])
	assert.Regexp(t, `^ocfp-dns-check-[0-9a-f]{32}$`, posted["content"])

	for _, a := range p.auth {
		assert.Equal(t, "Bearer "+zoneCheckToken, a, "the probe runs with the pasted token")
	}
}

func TestProbeZoneEditValueIsRandom(t *testing.T) {
	t.Parallel()

	a, b := probeAnswers(nil), probeAnswers(nil)
	require.NoError(t, probe(t, a))
	require.NoError(t, probe(t, b))
	assert.NotEqual(t, a.value, b.value)
}

func TestProbeNameTrimsTheZone(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "_ocfp-dns-check.example.com", ProbeName(" example.com. "))
}

// TestProbeZoneEditNeverTouchesAnExistingRecord checks that a record by
// the probe's name is listed in the refusal and left alone.
func TestProbeZoneEditNeverTouchesAnExistingRecord(t *testing.T) {
	t.Parallel()

	p := probeAnswers(map[string]func(*probeDoer, *http.Request) (int, string){
		http.MethodGet: func(*probeDoer, *http.Request) (int, string) {
			return http.StatusOK, `{"success":true,"result":[{"id":"rec-9","type":"TXT","name":"_ocfp-dns-check.example.com","content":"x"},` +
				`{"id":"rec-8","type":"TXT","name":"_ocfp-dns-check.example.com","content":"y"}]}`
		},
	})

	err := probe(t, p)
	require.Error(t, err)
	assert.Equal(t, CodeProbeExists, CodeOf(err))
	assert.Contains(t, err.Error(), "_ocfp-dns-check.example.com")
	assert.Contains(t, err.Error(), "rec-9, rec-8")
	assert.Equal(t, []string{"GET " + probeRecords}, p.seen, "nothing is written or deleted")
}

func TestProbeZoneEditRefusesWhenTheListingFails(t *testing.T) {
	t.Parallel()

	p := probeAnswers(map[string]func(*probeDoer, *http.Request) (int, string){
		http.MethodGet: func(*probeDoer, *http.Request) (int, string) {
			return http.StatusForbidden, `{"success":false,"errors":[{"code":10000,"message":"Authentication error ` + zoneCheckToken + `"}]}`
		},
	})

	err := probe(t, p)
	require.Error(t, err)
	assert.Equal(t, CodeRecordsRefused, CodeOf(err))
	assert.Equal(t, []string{"GET " + probeRecords}, p.seen)
}

// TestProbeZoneEditRefusesAWriteTheTokenCannotMake checks that a refused
// write blames the token's edit permission, and that ocfp still looks
// for a record it might have left before it refuses.
func TestProbeZoneEditRefusesAWriteTheTokenCannotMake(t *testing.T) {
	t.Parallel()

	p := probeAnswers(map[string]func(*probeDoer, *http.Request) (int, string){
		http.MethodPost: func(*probeDoer, *http.Request) (int, string) {
			return http.StatusForbidden, `{"success":false,"errors":[{"code":10000,"message":"Authentication error ` + zoneCheckToken + `"}]}`
		},
	})

	err := probe(t, p)
	require.Error(t, err)
	assert.Equal(t, CodeEditRefused, CodeOf(err))
	assert.Contains(t, err.Error(), "DNS edit")
	assert.Equal(t, []string{"GET " + probeRecords, "POST " + probeRecords, "GET " + probeRecords}, p.seen)
}

// TestProbeZoneEditDeletesARecordAFailedWriteLeft checks that a write
// that fails after the record landed still has its record deleted by id.
func TestProbeZoneEditDeletesARecordAFailedWriteLeft(t *testing.T) {
	t.Parallel()

	gets := 0

	p := probeAnswers(map[string]func(*probeDoer, *http.Request) (int, string){
		http.MethodPost: func(*probeDoer, *http.Request) (int, string) {
			return http.StatusBadGateway, ``
		},
		http.MethodGet: func(p *probeDoer, _ *http.Request) (int, string) {
			gets++
			if gets == 1 {
				return http.StatusOK, `{"success":true,"result":[]}`
			}

			return http.StatusOK, `{"success":true,"result":[{"id":"rec-other","content":"\"someone-else\""},` +
				`{"id":"rec-2","content":"\"` + p.value + `\""}]}`
		},
	})

	err := probe(t, p)
	require.Error(t, err)
	assert.Equal(t, CodeEditRefused, CodeOf(err))
	assert.Equal(t, []string{
		"GET " + probeRecords, "POST " + probeRecords, "GET " + probeRecords, "DELETE " + probeRecords + "/rec-2",
	}, p.seen, "only the record holding the probe's value is deleted")
}

func TestProbeZoneEditNamesARecordItCouldNotDelete(t *testing.T) {
	t.Parallel()

	for name, status := range map[string]int{"refused": http.StatusForbidden, "server error": http.StatusInternalServerError} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := probeAnswers(map[string]func(*probeDoer, *http.Request) (int, string){
				http.MethodDelete: func(*probeDoer, *http.Request) (int, string) { return status, `` },
			})

			err := probe(t, p)
			require.Error(t, err)
			assert.Equal(t, CodeProbeLeft, CodeOf(err))
			assert.Contains(t, err.Error(), "rec-1")
			assert.Contains(t, err.Error(), "_ocfp-dns-check.example.com")
		})
	}
}

func TestProbeZoneEditCountsAGoneRecordAsDeleted(t *testing.T) {
	t.Parallel()

	p := probeAnswers(map[string]func(*probeDoer, *http.Request) (int, string){
		http.MethodDelete: func(*probeDoer, *http.Request) (int, string) { return http.StatusNotFound, `` },
	})

	require.NoError(t, probe(t, p))
}

// TestProbeZoneEditPutsALeftRecordFirst checks that when the write fails
// and ocfp can't tell whether a record landed, the refusal leads with the
// code the operator must act on.
func TestProbeZoneEditPutsALeftRecordFirst(t *testing.T) {
	t.Parallel()

	gets := 0

	p := probeAnswers(map[string]func(*probeDoer, *http.Request) (int, string){
		http.MethodPost: func(*probeDoer, *http.Request) (int, string) { return http.StatusBadGateway, `` },
		http.MethodGet: func(*probeDoer, *http.Request) (int, string) {
			gets++
			if gets == 1 {
				return http.StatusOK, `{"success":true,"result":[]}`
			}

			return http.StatusInternalServerError, `{"success":false,"errors":[{"code":1,"message":"` + zoneCheckToken + `"}]}`
		},
	})

	err := probe(t, p)
	require.Error(t, err)
	assert.Equal(t, CodeProbeLeft, CodeOf(err))
	assert.Contains(t, err.Error(), CodeEditRefused)
	assert.Contains(t, err.Error(), "_ocfp-dns-check.example.com")
}

func TestProbeZoneEditRefusesABadZoneWithoutACall(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ id, zone string }{{"", probeZone}, {"zone/../x", probeZone}, {"zone-abc", " . "}} {
		p := probeAnswers(nil)

		err := NewClient(zoneCheckToken, p).ProbeZoneEdit(context.Background(), tc.id, tc.zone)
		require.Error(t, err)
		assert.Equal(t, CodeZoneInvalid, CodeOf(err))
		assert.Empty(t, p.seen)
	}
}
