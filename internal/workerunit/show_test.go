//go:build unix

package workerunit

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

func TestShow_AfterPrepare(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	prepared, err := h.host.Prepare(context.Background())
	require.NoError(t, err)

	shown, err := Show(h.host.Layout)
	require.NoError(t, err)
	prepared.Signed = false
	assert.Equal(t, prepared, shown.Prepared)
	assert.Nil(t, shown.Status)

	var out bytes.Buffer
	require.NoError(t, PrintShown(&out, shown))
	assert.Contains(t, out.String(), prepared.Fingerprint)
	assert.Contains(t, out.String(), prepared.Confirmation)
	assert.Contains(t, out.String(), prepared.Link)
	assert.Contains(t, out.String(), "has not had an answer yet")
	assert.NotContains(t, out.String(), string(h.read(StateDir+"/"+installSeedFile)))
}

func TestShow_StatusSentences(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	prepared, err := h.host.Prepare(context.Background())
	require.NoError(t, err)

	cases := []struct {
		status ServiceStatus
		want   string
	}{
		{ServiceStatus{Phase: PhaseRefused, Code: enroll.CodeBlocUnknown, Answers: 1}, "isn't registered yet"},
		{ServiceStatus{Phase: PhaseRefused, Code: enroll.CodePendingFull, Answers: 1}, "lane of its own"},
		{ServiceStatus{Phase: PhaseRefused, Code: enroll.CodeRateLimited, Answers: 1}, "other machines"},
		{ServiceStatus{Phase: PhasePending, State: "pending", Answers: 1}, "waiting for a person to approve"},
		{ServiceStatus{Phase: PhaseApproved, Answers: 2}, "installing its worker on its own"},
	}

	for _, tc := range cases {
		tc.status.Request = prepared.RequestID
		tc.status.At = testNow
		require.NoError(t, writeStatusFile(h.path(StateDir+"/"+statusFile), tc.status))

		shown, err := Show(h.host.Layout)
		require.NoError(t, err)
		require.NotNil(t, shown.Status)
		assert.Contains(t, StatusSentence(shown.Status), tc.want)
	}

	// A status for another request is stale and isn't shown.
	require.NoError(t, writeStatusFile(h.path(StateDir+"/"+statusFile),
		ServiceStatus{Phase: PhasePending, Request: "other", Answers: 1, At: time.Now()}))

	shown, err := Show(h.host.Layout)
	require.NoError(t, err)
	assert.Nil(t, shown.Status)
}

func TestShow_NotConfigured(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	require.NoError(t, os.Remove(h.path(EnrollmentPath)))

	_, err := Show(h.host.Layout)
	require.ErrorIs(t, err, ErrNotConfigured)
}

func TestPrintShown_SaysWhenThereIsNoAddress(t *testing.T) {
	t.Parallel()

	var b strings.Builder

	require.NoError(t, PrintShown(&b, Shown{NoAddress: true}))
	assert.Contains(t, b.String(), "no enrollment address")
	assert.Contains(t, b.String(), "stopped")
}

const anewCommand = "'sudo ocfp worker enroll prepare --start --anew'"

// Each way the service stops asking has a sentence of its own, which names
// what to run next. The first one is about a person's removal, and none of
// the others blames a person.
func TestShow_EachStopHasItsOwnSentence(t *testing.T) {
	t.Parallel()

	seen := map[string]string{}

	for _, tc := range []struct {
		name   string
		status ServiceStatus
		want   []string
	}{
		{
			"a person removed the worker", ServiceStatus{Phase: PhaseRemoved, State: "removed", Answers: 1},
			[]string{"A person removed this worker", "stopped asking", anewCommand},
		},
		{
			"the release answered that the worker is revoked",
			ServiceStatus{Phase: PhaseRemoved, Code: enroll.CodeWorkerRevoked, Answers: 2},
			[]string{"A person removed this worker", "stopped asking", anewCommand},
		},
		{
			"the worker is enrolled already", ServiceStatus{Phase: PhaseStopped, Code: enroll.CodeAlreadyEnrolled, Answers: 1},
			[]string{"enrolled already", "stopped asking", anewCommand, "remove"},
		},
		{
			"the worker is installed", ServiceStatus{Phase: PhaseStopped, Answers: 3},
			[]string{"The bloc worker is installed", "stopped asking"},
		},
		{
			"another refusal", ServiceStatus{Phase: PhaseStopped, Code: "ENROLL_SOMETHING_NEW", Answers: 1},
			[]string{"ENROLL_SOMETHING_NEW", "stopped asking"},
		},
		{
			"the hosting route closed", ServiceStatus{Phase: PhaseStopped, Code: CodeHostingClosed},
			[]string{"closed", "stopped asking", "the bloc's Workers tab"},
		},
	} {
		got := StatusSentence(&tc.status)
		requireInOrder(t, got, tc.want...)

		if tc.status.Phase != PhaseRemoved {
			assert.NotContains(t, got, "A person removed", tc.name)
			assert.NotContains(t, seen, got, "%s says the same as %s", tc.name, seen[got])
		}

		assert.NotContains(t, got, "keeps", tc.name)
		seen[got] = tc.name
	}
}

// The bastion keeps asking after a rejection, and a new request with new
// keys is what a person can act on. The bloc's workers panel shows no
// rejected request, so the sentence sends nobody there to reopen one.
func TestShow_ARejectionNamesTheWayOn(t *testing.T) {
	t.Parallel()

	got := StatusSentence(&ServiceStatus{Phase: PhaseRejected, State: "rejected", Answers: 1})
	requireInOrder(t, got, "A person rejected the request", "every 10 minutes", "new keys", anewCommand)
	assert.NotContains(t, got, "reopen")
}

// A bastion that waits for the hosting route has no request yet, so show
// says where the wait stands. The same status is out of date once the
// bastion has an address.
func TestShow_TheHostingRoutesStatus(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.prepared()

	for _, tc := range []struct {
		status ServiceStatus
		want   string
	}{
		{ServiceStatus{Phase: PhaseWaiting, Code: CodeHostingNotReady, At: testNow}, "waiting for the hosting bloc"},
		{ServiceStatus{Phase: PhaseStopped, Code: CodeHostingClosed, At: testNow}, "closed"},
	} {
		h.write(EnrollmentPath, testAddressRaw(t)+"\n", 0o644)
		require.NoError(t, writeStatusFile(h.path(StateDir+"/"+statusFile), tc.status))

		shown, err := Show(h.host.Layout)
		require.NoError(t, err)
		assert.Nil(t, shown.Status, "the bastion has its address, so the wait is over")

		require.NoError(t, os.Remove(h.path(EnrollmentPath)))

		shown, err = Show(h.host.Layout)
		require.NoError(t, err)
		assert.True(t, shown.NoAddress)

		var b bytes.Buffer
		require.NoError(t, PrintShown(&b, shown))
		assert.Contains(t, b.String(), tc.want)
		assert.NotContains(t, b.String(), "no enrollment address yet")
	}

	// An enrollment's status without its address is not about the route.
	require.NoError(t, writeStatusFile(h.path(StateDir+"/"+statusFile),
		ServiceStatus{Phase: PhasePending, Request: "r-1", Answers: 1, At: testNow}))

	_, err := Show(h.host.Layout)
	require.ErrorIs(t, err, ErrNotConfigured)
}
