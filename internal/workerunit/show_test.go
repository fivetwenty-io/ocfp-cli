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
