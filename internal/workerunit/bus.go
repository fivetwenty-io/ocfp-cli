package workerunit

import (
	"context"
	"errors"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// The errors a Bus returns that the enrollment service tells apart.
var (
	// ErrNoAnswer reports an ask or a release read that got no answer
	// in time, or no responder, so the service asks again after its
	// backoff.
	ErrNoAnswer = errors.New("the bus gave no answer in time")

	// ErrCredentialRefused reports that the bus refused the install
	// credential, so the service asks for a fresh one at once.
	ErrCredentialRefused = errors.New("the bus refused the install credential")

	// ErrConnectionLost reports a connection the bus closed, which can
	// never answer again, so the service connects again at once rather
	// than ask again on it.
	ErrConnectionLost = errors.New("the bus closed the connection")
)

// Link is what the service connects to the bus with: the address, the
// bloc, the install key's seed, which signs the connection's nonce, and
// the saved ca.pem when the address carries a CA pin. SaveCA keeps the
// root a pinned handshake verified, when no root was saved yet.
type Link struct {
	Address enroll.Address
	Bloc    string
	Seed    []byte
	CA      []byte
	SaveCA  func(pem []byte) error
}

// Bus is the enrollment service's way to the managing system. Ask sends
// the signed request through the admission account and returns the
// answer DecodeAnswer accepted for it. OpenRelease connects with an
// install credential for the release read of worker.
type Bus interface {
	Ask(ctx context.Context, l Link, body []byte, request string) (enroll.Answer, error)
	OpenRelease(ctx context.Context, l Link, worker, credential string) (Release, error)
}

// Release is one connection under an install credential. It sends one
// request at a time and returns the decoded answer.
type Release interface {
	Manifest(ctx context.Context) (enroll.ManifestAnswer, error)
	Chunk(ctx context.Context, r enroll.ChunkRequest) (enroll.ChunkAnswer, error)
	Status(ctx context.Context, r enroll.StatusRequest) (enroll.StatusAnswer, error)
	Close()
}

// askTimeout bounds one ask or one release read.
const askTimeout = 30 * time.Second
