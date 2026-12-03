package workerunit

import (
	"context"
	"errors"
	"testing"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
)

// busError tells a closed connection apart from a request that got no
// answer, because only a new connection can answer after a close.
func TestBusError_TellsAClosedConnectionApart(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err  error
		want error
		not  error
	}{
		"closed":       {err: nats.ErrConnectionClosed, want: ErrConnectionLost, not: ErrNoAnswer},
		"closed wraps": {err: errors.Join(nats.ErrConnectionClosed, nats.ErrMaxSubscriptionsExceeded), want: ErrConnectionLost, not: ErrNoAnswer},
		"timeout":      {err: nats.ErrTimeout, want: ErrNoAnswer, not: ErrConnectionLost},
		"deadline":     {err: context.DeadlineExceeded, want: ErrNoAnswer, not: ErrConnectionLost},
		"no responder": {err: nats.ErrNoResponders, want: ErrNoAnswer, not: ErrConnectionLost},
		"expired":      {err: errors.Join(nats.ErrConnectionClosed, nats.ErrAuthExpired), want: ErrCredentialRefused, not: ErrConnectionLost},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := busError(nil, tc.err)
			assert.ErrorIs(t, got, tc.want)
			assert.NotErrorIs(t, got, tc.not)
			assert.ErrorIs(t, got, tc.err, "the mapped error keeps the client's")
		})
	}
}
