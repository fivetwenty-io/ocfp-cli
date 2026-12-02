package bastion

import (
	"context"
	"errors"
	"fmt"
	"net"

	gossh "golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// Refusal codes of the registration file command. Each refusal writes
// nothing, because the file may only hold a key that is both on record and
// the one the bastion presents.
const (
	// CodeRegistrationHostKeyNotRecorded refuses when the bloc's vault
	// holds no bastion host key fingerprint, as for a bloc whose bootstrap
	// never recorded one.
	CodeRegistrationHostKeyNotRecorded = "REGISTRATION_HOST_KEY_NOT_RECORDED"
	// CodeRegistrationHostKeyMismatch refuses when the bastion presents
	// another ed25519 host key than the recorded one.
	CodeRegistrationHostKeyMismatch = "REGISTRATION_HOST_KEY_MISMATCH"
	// CodeRegistrationScanFailed refuses when the bastion's ed25519 host
	// key could not be read from the live bastion.
	CodeRegistrationScanFailed = "REGISTRATION_SCAN_FAILED"
)

// errHostKeyScanned ends the keyscan handshake once the key is captured,
// because the scan needs no session.
var errHostKeyScanned = errors.New("the bastion's ed25519 host key was read")

// RegistrationSources is what WriteRegistrationFromRecord reaches outside
// itself. A zero Scan reads the live bastion, and a zero DataHome means the
// workstation's data directory.
type RegistrationSources struct {
	// OpenVault opens the bloc's vault and returns a function that closes it.
	OpenVault func(bloc string) (vault.FirstRunVault, func(), error)
	// Scan returns the ed25519 host key the bastion at address presents.
	Scan func(ctx context.Context, address string) (gossh.PublicKey, error)
	// DataHome is the data directory the registration file goes under.
	DataHome string
}

// LiveRegistrationSources reaches the bloc's real vault and the real
// bastion, and writes under the workstation's data directory.
func LiveRegistrationSources() RegistrationSources {
	return RegistrationSources{
		OpenVault: vault.OpenBlocFirstRunVault,
		Scan:      scanEd25519HostKey,
		DataHome:  config.DataHome(),
	}
}

// WriteRegistrationFromRecord writes the bloc registration file for a bloc
// that was bootstrapped before the file existed. It reads the host key
// fingerprint the bootstrap recorded in the bloc's vault, checks it against
// the ed25519 host key the bastion at address presents now, and writes the
// same file the bootstrap writes, through the same writer. It refuses with
// a coded error, writing nothing, when the vault holds no fingerprint, when
// the bastion can't be scanned, or when its key is not the recorded one.
func WriteRegistrationFromRecord(ctx context.Context, src RegistrationSources, bloc, provider, address string) (string, error) {
	recorded, err := recordedHostKeyFingerprint(src, bloc)
	if err != nil {
		return "", err
	}

	scan := src.Scan
	if scan == nil {
		scan = scanEd25519HostKey
	}

	key, err := scan(ctx, address)
	if err != nil {
		return "", refuseHostKey(CodeRegistrationScanFailed,
			fmt.Sprintf("the bastion's ed25519 host key could not be read from %s (%v), so nothing was written", address, err))
	}

	live := gossh.FingerprintSHA256(key)
	if live != recorded {
		return "", refuseHostKey(CodeRegistrationHostKeyMismatch,
			fmt.Sprintf("the bastion presents the host key %s, but the bloc's vault records %s, so nothing was written; "+
				"if the bastion was rebuilt, record its new key first", live, recorded))
	}

	return writeRegistrationFile(src.dataHome(), bloc, provider, recorded)
}

func (s RegistrationSources) dataHome() string {
	if s.DataHome != "" {
		return s.DataHome
	}

	return config.DataHome()
}

// recordedHostKeyFingerprint reads the fingerprint the bootstrap recorded,
// and refuses when the vault holds none or holds something else. A vault
// that can't be read is reported as that, never as a missing record.
func recordedHostKeyFingerprint(src RegistrationSources, bloc string) (string, error) {
	store, closeVault, err := src.OpenVault(bloc)
	if err != nil {
		return "", fmt.Errorf("opening the bloc's vault: %w", err)
	}

	defer closeVault()

	recorded, err := vault.ReadBastionHostKeyFingerprint(store, bloc)
	if err != nil {
		return "", fmt.Errorf("reading the recorded bastion host key: %w", err)
	}

	if vault.CheckHostKeyFingerprint(recorded) != nil {
		return "", refuseHostKey(CodeRegistrationHostKeyNotRecorded,
			fmt.Sprintf("the bloc's vault holds no bastion host key fingerprint at %s, so nothing was written; "+
				"run the bastion init for the bloc to record one", vault.BastionRecordPath(bloc)))
	}

	return recorded, nil
}

// scanEd25519HostKey makes one handshake to address that offers only the
// ed25519 host key algorithm, and returns the key the bastion presents. The
// handshake stops once the host's signature over the key exchange has been
// verified, before any authentication, and it is bounded by
// hostKeyProofTimeout.
//
//nolint:ireturn // gossh.PublicKey is the crypto/ssh interface
func scanEd25519HostKey(ctx context.Context, address string) (gossh.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, hostKeyProofTimeout)
	defer cancel()

	var dialer net.Dialer

	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller turns any failure into a coded refusal
	}

	defer func() { _ = conn.Close() }()

	deadline, _ := ctx.Deadline()

	err = conn.SetDeadline(deadline)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller turns any failure into a coded refusal
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	var scanned gossh.PublicKey

	//nolint:exhaustruct // the scan sends no user and no authentication
	config := &gossh.ClientConfig{
		HostKeyAlgorithms: []string{gossh.KeyAlgoED25519},
		HostKeyCallback: func(_ string, _ net.Addr, key gossh.PublicKey) error {
			scanned = key

			return errHostKeyScanned
		},
		Timeout: hostKeyProofTimeout,
	}

	sshConn, _, _, err := gossh.NewClientConn(conn, address, config)
	if err == nil {
		_ = sshConn.Close()

		return nil, errNoHostKeyScanned
	}

	if errors.Is(err, errHostKeyScanned) && scanned != nil && scanned.Type() == gossh.KeyAlgoED25519 {
		return scanned, nil
	}

	return nil, err //nolint:wrapcheck // the caller turns any failure into a coded refusal
}

var errNoHostKeyScanned = errors.New("the bastion presented no host key")
