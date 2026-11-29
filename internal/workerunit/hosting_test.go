//go:build unix

package workerunit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hostingContract is the hosting route's contract, which the managing
// system's side holds to as well.
type hostingContract struct {
	Request struct {
		Method           string            `json:"method"`
		Headers          map[string]string `json:"headers"`
		FollowsRedirects bool              `json:"followsRedirects"`
	} `json:"request"`
	MaxBody int `json:"maxBody"`
	Answers []struct {
		Status int    `json:"status"`
		Body   string `json:"body"`
		Then   string `json:"then"`
	} `json:"answers"`
}

func readHostingContract(t *testing.T) hostingContract {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("testdata", "hosting-route.json"))
	require.NoError(t, err)

	var c hostingContract

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(&c))

	return c
}

// roundTrip is a transport that answers from a function, with no
// socket.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func answer(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

const testToken = "tok-0123456789abcdef"

const testRoute = "https://console.example.com/api/v1/setup/hosting/address"

func TestHostingContract_Request(t *testing.T) {
	t.Parallel()

	c := readHostingContract(t)
	assert.Equal(t, maxHostingBody, c.MaxBody)

	var seen *http.Request

	h := HTTPHosting{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		seen = r

		return answer(http.StatusFound, ""), nil
	})}

	status, _, err := h.Get(context.Background(), testRoute, testToken, nil)
	require.NoError(t, err)
	assert.Equal(t, http.StatusFound, status, "a redirect is never followed, so the token goes nowhere else")
	assert.False(t, c.Request.FollowsRedirects)

	require.NotNil(t, seen)
	assert.Equal(t, c.Request.Method, seen.Method)

	for k, v := range c.Request.Headers {
		assert.Equal(t, strings.ReplaceAll(v, "<token>", testToken), seen.Header.Get(k), k)
	}
}

func TestHostingContract_BodyBound(t *testing.T) {
	t.Parallel()

	h := HTTPHosting{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		return answer(http.StatusOK, strings.Repeat("x", maxHostingBody+1)), nil
	})}

	_, _, err := h.Get(context.Background(), testRoute, testToken, nil)
	require.Error(t, err)

	h.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("no route to host") })
	_, _, err = h.Get(context.Background(), testRoute, testToken, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), testToken)
}

func TestHostingContract_Answers(t *testing.T) {
	t.Parallel()

	ca, pin := testCA(t, "deployment")
	_, otherPin := testCA(t, "other")
	good := addressWithPin(t, pin)

	fill := strings.NewReplacer(
		"<enrollment address with another pin>", addressWithPin(t, otherPin),
		"<enrollment address>", good,
	)

	for _, a := range readHostingContract(t).Answers {
		body := fill.Replace(a.Body)
		v := readHostingAnswer(a.Status, []byte(body), ca)

		switch a.Then {
		case "adopt":
			assert.Equal(t, good, v.address, a.Status)
		case "stop":
			assert.True(t, v.closed, a.Status)
			assert.Empty(t, v.address)
		case "retry":
			assert.False(t, v.closed, "%d %s", a.Status, a.Body)
			assert.Empty(t, v.address, "%d %s", a.Status, a.Body)
		default:
			t.Fatalf("the contract names an unknown outcome %q", a.Then)
		}

		assert.NotContains(t, v.reason, good, "the reason never names the address")
	}
}

// fakeHosting answers each Get with the next scripted answer.
type fakeHosting struct {
	answers []struct {
		status int
		body   string
		err    error
	}
	gets int
}

func (f *fakeHosting) add(status int, body string, err error) {
	f.answers = append(f.answers, struct {
		status int
		body   string
		err    error
	}{status, body, err})
}

func (f *fakeHosting) Get(_ context.Context, route, token string, _ []byte) (int, []byte, error) {
	a := f.answers[min(f.gets, len(f.answers)-1)]
	f.gets++

	if route != testRoute || token != testToken {
		return 0, nil, errors.New("the route or the token is not the one await kept")
	}

	return a.status, []byte(a.body), a.err
}

// awaitRig is a bastion with no address, on which await ran.
func awaitRig(t *testing.T) (*harness, []byte, string) {
	t.Helper()

	h := newHarness(t)
	require.NoError(t, os.Remove(h.path(EnrollmentPath)))

	ca, pin := testCA(t, "deployment")

	out, err := h.host.Await(context.Background(), testRoute, testToken, ca)
	require.NoError(t, err)
	assert.False(t, out.Configured)

	return h, ca, pin
}

func TestAwaitHosting_PollsUntilTheRouteGivesTheAddress(t *testing.T) {
	t.Parallel()

	h, _, pin := awaitRig(t)
	_, otherPin := testCA(t, "other")
	good := addressWithPin(t, pin)

	hosting := &fakeHosting{}
	hosting.add(0, "", errors.New("no route to host"))
	hosting.add(http.StatusConflict, `{"code":"SETUP_HOSTING_NOT_READY"}`, nil)
	hosting.add(http.StatusTooManyRequests, "", nil)
	hosting.add(http.StatusOK, `{"address":"`+addressWithPin(t, otherPin)+`"}`, nil)
	hosting.add(http.StatusOK, `{"address":"`+good+`"}`, nil)

	clock := &fakeClock{now: testNow, limit: 20}
	reads := &readRecorder{}
	svc := &Service{
		Layout: h.host.Layout, Hosting: hosting, Now: clock.Now, Sleep: clock.Sleep,
		Log: h.log, Read: reads.Read, Rand: func() float64 { return 0.5 },
	}

	require.NoError(t, svc.Run(context.Background()))
	assert.Equal(t, 5, hosting.gets)
	assert.Len(t, clock.sleeps, 4)

	for _, d := range clock.sleeps {
		assert.Positive(t, d)
	}

	assert.Equal(t, good+"\n", string(h.read(AwaitDir+"/"+awaitAddrFile)))
	assert.Equal(t, os.FileMode(0o600), h.mode(AwaitDir+"/"+awaitAddrFile).Perm())
	assert.True(t, h.exists(AwaitDir+"/"+readyFile))

	log := h.log.String()
	for _, secret := range []string{testToken, testRoute, good, pin} {
		assert.NotContains(t, log, secret)
	}

	reads.requireNeverRead(t, h)
}

func TestAwaitHosting_StopsWhenTheRouteCloses(t *testing.T) {
	t.Parallel()

	h, _, _ := awaitRig(t)

	hosting := &fakeHosting{}
	hosting.add(http.StatusGone, `{"code":"SETUP_HOSTING_CLOSED"}`, nil)

	clock := &fakeClock{now: testNow, limit: 5}
	svc := &Service{Layout: h.host.Layout, Hosting: hosting, Now: clock.Now, Sleep: clock.Sleep, Log: h.log}

	err := svc.Run(context.Background())
	require.ErrorIs(t, err, errHostingClosed)
	assert.Equal(t, ExitStopped, ExitStatus(err))
	assert.False(t, h.exists(AwaitDir+"/"+readyFile))
}
