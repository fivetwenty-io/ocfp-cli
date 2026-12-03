package workerunit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// NATSBus is the Bus of a bastion. Each ask is one short connection to
// the admission account, and each release read one connection under the
// install credential, so no connection outlives the credential it was
// opened with.
type NATSBus struct {
	Now func() time.Time
}

func (b NATSBus) now() time.Time {
	if b.Now == nil {
		return time.Now()
	}

	return b.Now()
}

// Ask connects to the admission account as the install key, sends body
// on the install key's request subject, and decodes the answer for
// request.
func (b NATSBus) Ask(ctx context.Context, l Link, body []byte, request string) (enroll.Answer, error) {
	kp, key, err := linkKey(l)
	if err != nil {
		return enroll.Answer{}, err
	}
	defer kp.Wipe()

	subject, err := l.Address.RequestSubject(l.Bloc, key)
	if err != nil {
		return enroll.Answer{}, err
	}

	inbox, err := l.Address.InboxPrefix(key)
	if err != nil {
		return enroll.Answer{}, err
	}

	mint, err := enroll.MintAdmissionUser(l.Address.AdmissionAccount, key, b.now())
	if err != nil {
		return enroll.Answer{}, err
	}

	nc, err := connect(l, kp, mint, nats.CustomInboxPrefix(inbox))
	if err != nil {
		return enroll.Answer{}, err
	}
	defer nc.Close()

	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()

	msg, err := nc.RequestWithContext(ctx, subject, body)
	if err != nil {
		return enroll.Answer{}, busError(nc, err)
	}

	return enroll.DecodeAnswer(msg.Data, request)
}

// OpenRelease connects to the worker account under credential, which
// the approval answer minted for the install key, and listens on the
// worker's release inbox alone.
func (b NATSBus) OpenRelease(_ context.Context, l Link, worker, credential string) (Release, error) {
	kp, _, err := linkKey(l)
	if err != nil {
		return nil, err
	}

	inbox, err := l.Address.ReleaseInbox(l.Bloc, worker)
	if err != nil {
		kp.Wipe()

		return nil, err
	}

	subjects := map[string]string{}

	for _, op := range []string{enroll.ReleaseManifest, enroll.ReleaseChunk, enroll.ReleaseStatus} {
		if subjects[op], err = l.Address.ReleaseSubject(l.Bloc, worker, op); err != nil {
			kp.Wipe()

			return nil, err
		}
	}

	nc, err := connect(l, kp, credential)

	kp.Wipe()

	if err != nil {
		return nil, err
	}

	sub, err := nc.SubscribeSync(inbox)
	if err != nil {
		nc.Close()

		return nil, busError(nc, err)
	}

	return &natsRelease{nc: nc, sub: sub, inbox: inbox, subjects: subjects}, nil
}

// linkKey reads the install key's seed.
func linkKey(l Link) (nkeys.KeyPair, string, error) {
	kp, err := nkeys.FromSeed(l.Seed)
	if err != nil {
		return nil, "", errors.New("the install key's seed does not read")
	}

	key, err := kp.PublicKey()
	if err != nil {
		kp.Wipe()

		return nil, "", errors.New("the install key's seed does not read")
	}

	return kp, key, nil
}

// connect opens one connection that signs the server's nonce with kp
// and presents token, and saves the pinned root once a pinned handshake
// verified it. It never reconnects.
func connect(l Link, kp nkeys.KeyPair, token string, extra ...nats.Option) (*nats.Conn, error) {
	tlsConfig, pinned, err := enroll.BusTLSConfig(l.Address, l.CA)
	if err != nil {
		return nil, err
	}

	opts := append([]nats.Option{
		nats.Name(ServiceUser),
		nats.UserJWT(
			func() (string, error) { return token, nil },
			func(nonce []byte) ([]byte, error) { return kp.Sign(nonce) },
		),
		nats.Secure(tlsConfig),
		nats.NoReconnect(),
		nats.Timeout(askTimeout),
		nats.NoCallbacksAfterClientClose(),
	}, extra...)

	nc, err := nats.Connect(l.Address.BusURL, opts...)
	if err != nil {
		return nil, busError(nil, err)
	}

	if pinned != nil && l.SaveCA != nil {
		if pem := pinned.PEM(); len(pem) > 0 {
			if err := l.SaveCA(pem); err != nil {
				nc.Close()

				return nil, fmt.Errorf("saving the bus's pinned root: %w", err)
			}
		}
	}

	return nc, nil
}

// busError maps a client error to the errors the service tells apart.
func busError(nc *nats.Conn, err error) error {
	if nc != nil {
		if last := nc.LastError(); last != nil {
			err = errors.Join(err, last)
		}
	}

	switch {
	case errors.Is(err, nats.ErrAuthorization), errors.Is(err, nats.ErrAuthExpired), errors.Is(err, nats.ErrAuthRevoked):
		return fmt.Errorf("%w: %w", ErrCredentialRefused, err)
	case errors.Is(err, nats.ErrConnectionClosed), nc != nil && nc.IsClosed():
		return fmt.Errorf("%w: %w", ErrConnectionLost, err)
	case errors.Is(err, nats.ErrNoResponders), errors.Is(err, nats.ErrTimeout),
		errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %w", ErrNoAnswer, err)
	}

	return err
}

// natsRelease is a release read connection. It publishes each request
// with the worker's release inbox as its reply, and it skips an answer
// that is not the one it waits for, such as a late answer to a request
// that timed out.
type natsRelease struct {
	nc       *nats.Conn
	sub      *nats.Subscription
	inbox    string
	subjects map[string]string
}

func (r *natsRelease) Close() {
	_ = r.sub.Unsubscribe()
	r.nc.Close()
}

func (r *natsRelease) Manifest(ctx context.Context) (enroll.ManifestAnswer, error) {
	var out enroll.ManifestAnswer

	err := r.roundTrip(ctx, enroll.ReleaseManifest, enroll.ManifestRequest{}, func(b []byte) bool {
		a, err := enroll.DecodeRelease[enroll.ManifestAnswer](b)
		out = a

		return err == nil
	})

	return out, err
}

func (r *natsRelease) Chunk(ctx context.Context, req enroll.ChunkRequest) (enroll.ChunkAnswer, error) {
	var out enroll.ChunkAnswer

	err := r.roundTrip(ctx, enroll.ReleaseChunk, req, func(b []byte) bool {
		a, err := enroll.DecodeRelease[enroll.ChunkAnswer](b)
		out = a

		return err == nil && (a.Refusal != nil || a.Answers(req))
	})

	return out, err
}

func (r *natsRelease) Status(ctx context.Context, req enroll.StatusRequest) (enroll.StatusAnswer, error) {
	var out enroll.StatusAnswer

	err := r.roundTrip(ctx, enroll.ReleaseStatus, req, func(b []byte) bool {
		a, err := enroll.DecodeRelease[enroll.StatusAnswer](b)
		out = a

		return err == nil
	})

	return out, err
}

func (r *natsRelease) roundTrip(ctx context.Context, op string, req any, accept func([]byte) bool) error {
	body, err := encodeReleaseRequest(req)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()

	if err := r.nc.PublishRequest(r.subjects[op], r.inbox, body); err != nil {
		return busError(r.nc, err)
	}

	for {
		msg, err := r.sub.NextMsgWithContext(ctx)
		if err != nil {
			return busError(r.nc, err)
		}

		if accept(msg.Data) {
			return nil
		}
	}
}

func encodeReleaseRequest(req any) ([]byte, error) {
	switch m := req.(type) {
	case enroll.ManifestRequest:
		return enroll.EncodeRelease(m)
	case enroll.ChunkRequest:
		return enroll.EncodeRelease(m)
	case enroll.StatusRequest:
		return enroll.EncodeRelease(m)
	}

	return nil, fmt.Errorf("%T is not a release request", req)
}
