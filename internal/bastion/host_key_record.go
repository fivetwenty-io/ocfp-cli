package bastion

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/provision"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// Refusal codes of the bastion host key record. Each refusal records
// nothing, because only a key the bastion proved it holds may reach the
// bloc's config tree.
const (
	// CodeBastionHostKeyUnverified refuses when the bloc build's session
	// holds no host key that its own known_hosts check accepted.
	CodeBastionHostKeyUnverified = "BASTION_HOST_KEY_UNVERIFIED"
	// CodeBastionHostKeyReadFailed refuses when the bastion's ed25519 host
	// public key couldn't be read over the verified session, or wasn't an
	// ed25519 key.
	CodeBastionHostKeyReadFailed = "BASTION_HOST_KEY_READ_FAILED"
	// CodeBastionHostKeyProofFailed refuses when the bastion didn't prove,
	// in an ed25519-only handshake, that it holds the key it reported.
	CodeBastionHostKeyProofFailed = "BASTION_HOST_KEY_PROOF_FAILED"
)

const (
	// hostKeyProofTimeout bounds the proof handshake, from the dial to the
	// host key check.
	hostKeyProofTimeout = 30 * time.Second
	// maxHostPublicKeyLine bounds the host public key read. An ed25519
	// authorized_keys line with a long comment is well under it.
	maxHostPublicKeyLine = 8 << 10
)

// errHostKeyProven ends the proof handshake once the host key check
// accepted the key, because the proof needs no session.
var errHostKeyProven = errors.New("the bastion proved it holds the ed25519 host key")

func refuseHostKey(code, detail string) *firstrun.Error {
	return &firstrun.Error{Code: code, Detail: detail}
}

// recordBastionHostKey is the bastion_host_key phase. It records the
// bastion's ed25519 host key fingerprint in the bloc's bastion leaf and
// refuses with a coded error, recording nothing, when it can't prove the
// key. From the workstation, the key comes from the bloc build's own
// verified SSH session. On the bastion itself, it comes from the host's
// own public key file. The write runs on the bastion against the bloc's
// own vault target, so it lands where vault_populate wrote and not in the
// workstation's inception vault. A bastion recycle that changes the key
// rewrites the leaf. The phase then writes the bloc registration file on
// the machine where it ran, so the bloc registration form can fill the key
// in.
func (m *Manager) recordBastionHostKey(ctx context.Context) error {
	if m.skipForDryRun("record the bastion's ed25519 host key fingerprint", "bloc", m.config.Name) {
		return nil
	}

	key, err := m.bastionOwnEd25519HostKey(ctx, workerunit.HostPublicKeyPath)
	if err != nil {
		return err
	}

	fingerprint := gossh.FingerprintSHA256(key)

	script, err := provision.BastionHostKeyRecordScript(fingerprint)
	if err != nil {
		return err //nolint:wrapcheck // already a coded refusal with its context
	}

	err = m.executeScript(ctx, script, "bastion-host-key")
	if err != nil {
		return fmt.Errorf("recording the bastion's host key fingerprint: %w", err)
	}

	m.log.Infow("Recorded the bastion's ed25519 host key fingerprint",
		"bloc", m.config.Name, "fingerprint", fingerprint)

	m.keepRegistrationFile(fingerprint)

	return nil
}

// bastionOwnEd25519HostKey returns the bastion's ed25519 host key once the
// key is the bastion's own. A bloc build whose session verified no host key
// is refused before anything runs. Host keys the bastion inherited from its
// template are replaced first, and the new ed25519 key is then read, proved,
// and trusted in known_hosts in place of the template's.
//
//nolint:ireturn // gossh.PublicKey is the crypto/ssh interface
func (m *Manager) bastionOwnEd25519HostKey(ctx context.Context, path string) (gossh.PublicKey, error) {
	_, local := m.sshClient.(*LocalCommandExecutor)

	if !local {
		session, ok := m.sshClient.(verifiedHostKeySession)
		if !ok || session.HostKey() == nil {
			return nil, refuseHostKey(CodeBastionHostKeyUnverified,
				"the bloc build's SSH session holds no host key that its known_hosts check accepted, so nothing was recorded")
		}
	}

	replaced, err := m.replaceTemplateHostKeys(ctx)
	if err != nil {
		return nil, err
	}

	key, err := m.bastionEd25519HostKey(ctx, path, replaced)
	if err != nil {
		return nil, err
	}

	if replaced && !local {
		m.trustReplacedHostKey(key)
	}

	return key, nil
}

// bastionEd25519HostKey returns the bastion's ed25519 host key. When init
// runs on the bastion itself, the key is read from the host's own public
// key file at path, and no proof handshake runs, because the process is
// already on the host whose key it reads. Otherwise the key is the one the
// bloc build's session verified, or one the bastion proved it holds. When
// replaced is true the bastion's keys changed after the session verified
// one, so the key is always read over the session and proved.
//
//nolint:ireturn // gossh.PublicKey is the crypto/ssh interface
func (m *Manager) bastionEd25519HostKey(ctx context.Context, path string, replaced bool) (gossh.PublicKey, error) {
	if _, local := m.sshClient.(*LocalCommandExecutor); local {
		line, err := readHostPublicKey(ctx, m.sshClient, path)
		if err != nil {
			return nil, refuseHostKey(CodeBastionHostKeyReadFailed,
				"the bastion's ed25519 host public key could not be read from its own disk, so nothing was recorded")
		}

		return parseEd25519HostKey(line)
	}

	var accepted gossh.PublicKey

	if session, ok := m.sshClient.(verifiedHostKeySession); ok {
		accepted = session.HostKey()
	}

	return verifiedEd25519HostKey(ctx, hostKeyProof{
		accepted: accepted,
		replaced: replaced,
		read: func(ctx context.Context) (string, error) {
			return readHostPublicKey(ctx, m.sshClient, path)
		},
		prove: func(ctx context.Context, want gossh.PublicKey) error {
			if m.sshAddress == "" {
				return errNoSSHAddress
			}

			return proveHostKey(ctx, m.sshAddress, want)
		},
	})
}

var errNoSSHAddress = errors.New("the bloc build's SSH address is not known")

// verifiedHostKeySession is the part of the bloc build's SSH client that
// reports the host key its known_hosts check accepted.
type verifiedHostKeySession interface {
	HostKey() gossh.PublicKey
}

// hostKeyProof gathers what verifiedEd25519HostKey needs: the key the
// session's host key check accepted, a read of the bastion's ed25519 host
// public key over that session, and a proof handshake against a key.
type hostKeyProof struct {
	// accepted is the host key the bloc build's session verified, or nil
	// when the session didn't verify one.
	accepted gossh.PublicKey
	// replaced reports that the bastion's host keys were replaced after
	// the session verified accepted, so accepted is no longer the key to
	// record, though the session it verified still reaches the bastion.
	replaced bool
	// read returns the bastion's ed25519 host public key line, read over
	// the verified session.
	read func(ctx context.Context) (string, error)
	// prove makes one ed25519-only handshake to the bastion that accepts
	// only want, and returns nil once the bastion proved it holds want.
	prove func(ctx context.Context, want gossh.PublicKey) error
}

// verifiedEd25519HostKey returns the bastion's ed25519 host key, and only
// one the bastion proved it holds. When the session verified an ed25519
// key, that key is the answer. Otherwise the ed25519 public key is read
// over the verified session and then proved in its own handshake, so a
// value the session merely carried is never taken on trust. Any failed
// step refuses with a coded error, and nothing falls back to an unproven
// key.
//
//nolint:ireturn // gossh.PublicKey is the crypto/ssh interface
func verifiedEd25519HostKey(ctx context.Context, proof hostKeyProof) (gossh.PublicKey, error) {
	if proof.accepted == nil {
		return nil, refuseHostKey(CodeBastionHostKeyUnverified,
			"the bloc build's SSH session holds no host key that its known_hosts check accepted, so nothing was recorded")
	}

	if proof.accepted.Type() == gossh.KeyAlgoED25519 && !proof.replaced {
		return proof.accepted, nil
	}

	line, err := proof.read(ctx)
	if err != nil {
		return nil, refuseHostKey(CodeBastionHostKeyReadFailed,
			"the bastion's ed25519 host public key could not be read over the verified session, so nothing was recorded")
	}

	want, err := parseEd25519HostKey(line)
	if err != nil {
		return nil, err
	}

	err = proof.prove(ctx, want)
	if err != nil {
		return nil, refuseHostKey(CodeBastionHostKeyProofFailed,
			"the bastion did not prove in an ed25519 handshake that it holds the ed25519 host key it reported, "+
				"so nothing was recorded")
	}

	return want, nil
}

// parseEd25519HostKey parses the bastion's host public key line, which
// must hold exactly one ed25519 key and nothing else.
//
//nolint:ireturn // gossh.PublicKey is the crypto/ssh interface
func parseEd25519HostKey(line string) (gossh.PublicKey, error) {
	refusal := refuseHostKey(CodeBastionHostKeyReadFailed,
		"the bastion's ed25519 host public key file does not hold one ed25519 key, so nothing was recorded")

	if len(line) > maxHostPublicKeyLine {
		return nil, refusal
	}

	key, _, _, rest, err := gossh.ParseAuthorizedKey([]byte(line))
	if err != nil || strings.TrimSpace(string(rest)) != "" || key.Type() != gossh.KeyAlgoED25519 {
		return nil, refusal
	}

	return key, nil
}

// readHostPublicKey reads the bastion's ed25519 host public key at path
// through session.
func readHostPublicKey(ctx context.Context, session SSHClient, path string) (string, error) {
	result, err := session.ExecuteCommand(ctx, "cat "+path)
	if err != nil {
		return "", err //nolint:wrapcheck // the caller turns any failure into a coded refusal
	}

	if result == nil || result.ExitCode != 0 {
		return "", errHostKeyReadEmpty
	}

	return result.Stdout, nil
}

var errHostKeyReadEmpty = errors.New("the host public key read returned nothing")

// proveHostKey makes one handshake to address that offers only the
// ed25519 host key algorithm and whose host key check accepts only want.
// The check runs after the handshake verified the host's signature over
// the key exchange, so accepting want proves the host holds its private
// half. The handshake stops there, before any authentication, and it is
// bounded by hostKeyProofTimeout.
func proveHostKey(ctx context.Context, address string, want gossh.PublicKey) error {
	ctx, cancel := context.WithTimeout(ctx, hostKeyProofTimeout)
	defer cancel()

	var dialer net.Dialer

	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return err //nolint:wrapcheck // the caller turns any failure into a coded refusal
	}

	defer func() { _ = conn.Close() }()

	deadline, _ := ctx.Deadline()

	err = conn.SetDeadline(deadline)
	if err != nil {
		return err //nolint:wrapcheck // the caller turns any failure into a coded refusal
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	wantBytes := want.Marshal()

	//nolint:exhaustruct // the proof sends no user and no authentication
	config := &gossh.ClientConfig{
		HostKeyAlgorithms: []string{gossh.KeyAlgoED25519},
		HostKeyCallback: func(_ string, _ net.Addr, key gossh.PublicKey) error {
			if bytes.Equal(key.Marshal(), wantBytes) {
				return errHostKeyProven
			}

			return errHostKeyNotProven
		},
		Timeout: hostKeyProofTimeout,
	}

	sshConn, _, _, err := gossh.NewClientConn(conn, address, config)
	if err == nil {
		// A handshake can't pass a check that never returns nil, but a
		// connection that somehow opened is closed and proves nothing.
		_ = sshConn.Close()

		return errHostKeyNotProven
	}

	if errors.Is(err, errHostKeyProven) {
		return nil
	}

	return err //nolint:wrapcheck // the caller turns any failure into a coded refusal
}

var errHostKeyNotProven = errors.New("the bastion presented another host key than the one it reported")
