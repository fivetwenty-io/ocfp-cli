package bastion

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
)

// testEd25519Signer returns an ed25519 host key made from a fixed seed byte.
func testEd25519Signer(t *testing.T, seed byte) gossh.Signer {
	t.Helper()

	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))

	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	return signer
}

// testECDSASigner returns a fresh ECDSA P-256 host key.
func testECDSASigner(t *testing.T) gossh.Signer {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	return signer
}

// startHostKeyServer runs an in-process SSH server on a loopback port that
// presents the given host keys, and returns its address. It serves each
// connection's handshake and then hangs up.
func startHostKeyServer(t *testing.T, hostKeys ...gossh.Signer) string {
	t.Helper()

	var lc net.ListenConfig

	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = listener.Close() })

	//nolint:exhaustruct // the test server needs host keys and no auth
	config := &gossh.ServerConfig{NoClientAuth: true}
	for _, key := range hostKeys {
		config.AddHostKey(key)
	}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			go func() {
				defer func() { _ = conn.Close() }()

				sshConn, chans, reqs, err := gossh.NewServerConn(conn, config)
				if err != nil {
					return
				}

				go gossh.DiscardRequests(reqs)

				for ch := range chans {
					_ = ch.Reject(gossh.Prohibited, "no channels")
				}

				_ = sshConn.Close()
			}()
		}
	}()

	return listener.Addr().String()
}

func authorizedLine(key gossh.PublicKey) string {
	return string(gossh.MarshalAuthorizedKey(key))
}

func mustNotRead(t *testing.T) func(context.Context) (string, error) {
	t.Helper()

	return func(context.Context) (string, error) {
		t.Error("the host public key was read although the session verified an ed25519 key")

		return "", errors.New("unexpected read")
	}
}

func mustNotProve(t *testing.T) func(context.Context, gossh.PublicKey) error {
	t.Helper()

	return func(context.Context, gossh.PublicKey) error {
		t.Error("a proof handshake ran when none was needed")

		return errors.New("unexpected proof")
	}
}

func assertHostKeyCode(t *testing.T, err error, want string) {
	t.Helper()

	if got := firstrun.CodeOf(err); got != want {
		t.Fatalf("refusal code = %q (%v), want %q", got, err, want)
	}
}

func TestVerifiedEd25519HostKeyRefusesAnUnverifiedSession(t *testing.T) {
	t.Parallel()

	_, err := verifiedEd25519HostKey(t.Context(), hostKeyProof{
		accepted: nil,
		read:     mustNotRead(t),
		prove:    mustNotProve(t),
	})
	assertHostKeyCode(t, err, CodeBastionHostKeyUnverified)
}

func TestVerifiedEd25519HostKeyTakesTheAcceptedEd25519Key(t *testing.T) {
	t.Parallel()

	accepted := testEd25519Signer(t, 1).PublicKey()

	got, err := verifiedEd25519HostKey(t.Context(), hostKeyProof{
		accepted: accepted,
		read:     mustNotRead(t),
		prove:    mustNotProve(t),
	})
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got.Marshal(), accepted.Marshal()) {
		t.Fatal("the recorded key is not the key the session accepted")
	}
}

func TestVerifiedEd25519HostKeyReadsAndProves(t *testing.T) {
	t.Parallel()

	hostECDSA := testECDSASigner(t)
	hostEd25519 := testEd25519Signer(t, 2)
	address := startHostKeyServer(t, hostECDSA, hostEd25519)

	reads := 0

	got, err := verifiedEd25519HostKey(t.Context(), hostKeyProof{
		accepted: hostECDSA.PublicKey(),
		read: func(context.Context) (string, error) {
			reads++

			return authorizedLine(hostEd25519.PublicKey()), nil
		},
		prove: func(ctx context.Context, want gossh.PublicKey) error {
			return proveHostKey(ctx, address, want)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if reads != 1 {
		t.Fatalf("reads = %d, want one", reads)
	}

	if !bytes.Equal(got.Marshal(), hostEd25519.PublicKey().Marshal()) {
		t.Fatal("the recorded key is not the bastion's ed25519 host key")
	}
}

func TestVerifiedEd25519HostKeyRefusesAMismatchedProofKey(t *testing.T) {
	t.Parallel()

	hostECDSA := testECDSASigner(t)
	address := startHostKeyServer(t, hostECDSA, testEd25519Signer(t, 3))

	// The session reports an ed25519 key that the host doesn't hold.
	reported := testEd25519Signer(t, 4).PublicKey()

	_, err := verifiedEd25519HostKey(t.Context(), hostKeyProof{
		accepted: hostECDSA.PublicKey(),
		read:     func(context.Context) (string, error) { return authorizedLine(reported), nil },
		prove: func(ctx context.Context, want gossh.PublicKey) error {
			return proveHostKey(ctx, address, want)
		},
	})
	assertHostKeyCode(t, err, CodeBastionHostKeyProofFailed)
}

func TestVerifiedEd25519HostKeyRefusesAFailedRead(t *testing.T) {
	t.Parallel()

	accepted := testECDSASigner(t).PublicKey()
	ed := testEd25519Signer(t, 5).PublicKey()

	for name, read := range map[string]func(context.Context) (string, error){
		"error":     func(context.Context) (string, error) { return "", errors.New("permission denied") },
		"empty":     func(context.Context) (string, error) { return "", nil },
		"garbage":   func(context.Context) (string, error) { return "not a key\n", nil },
		"ecdsa":     func(context.Context) (string, error) { return authorizedLine(accepted), nil },
		"two lines": func(context.Context) (string, error) { return authorizedLine(ed) + authorizedLine(ed), nil },
		"too long": func(context.Context) (string, error) {
			return strings.TrimSpace(authorizedLine(ed)) + " " + strings.Repeat("c", maxHostPublicKeyLine) + "\n", nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := verifiedEd25519HostKey(t.Context(), hostKeyProof{
				accepted: accepted,
				read:     read,
				prove:    mustNotProve(t),
			})
			assertHostKeyCode(t, err, CodeBastionHostKeyReadFailed)
		})
	}
}

func TestVerifiedEd25519HostKeyRefusesAFailedProofHandshake(t *testing.T) {
	t.Parallel()

	hostECDSA := testECDSASigner(t)
	ed := testEd25519Signer(t, 6).PublicKey()

	// A host that offers no ed25519 host key can't finish an ed25519-only
	// handshake.
	ecdsaOnly := startHostKeyServer(t, hostECDSA)

	// An address that no longer answers.
	var lc net.ListenConfig

	closed, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	gone := closed.Addr().String()
	_ = closed.Close()

	for name, address := range map[string]string{"no ed25519 host key": ecdsaOnly, "no answer": gone} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := verifiedEd25519HostKey(t.Context(), hostKeyProof{
				accepted: hostECDSA.PublicKey(),
				read:     func(context.Context) (string, error) { return authorizedLine(ed), nil },
				prove: func(ctx context.Context, want gossh.PublicKey) error {
					return proveHostKey(ctx, address, want)
				},
			})
			assertHostKeyCode(t, err, CodeBastionHostKeyProofFailed)
		})
	}
}

func TestProveHostKeyStopsWhenTheCallerCancels(t *testing.T) {
	t.Parallel()

	var lc net.ListenConfig

	// A listener that accepts and never speaks holds the handshake open.
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			t.Cleanup(func() { _ = conn.Close() })
		}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err = proveHostKey(ctx, listener.Addr().String(), testEd25519Signer(t, 7).PublicKey())
	if err == nil {
		t.Fatal("a canceled proof was reported as proven")
	}
}

// hostKeySession is a bloc build session that reports a verified host key,
// answers the host public key read with result and err, and fails each
// script it runs with scriptErr.
type hostKeySession struct {
	mockSSHClient

	accepted gossh.PublicKey
	// scan answers the host public key scan. Nil answers with no keys,
	// as for a bastion whose keys name no template.
	scan      *ssh.CommandResult
	result    *ssh.CommandResult
	err       error
	scriptErr error
}

func (s *hostKeySession) HostKey() gossh.PublicKey { return s.accepted } //nolint:ireturn // crypto/ssh interface

func (s *hostKeySession) ExecuteCommand(_ context.Context, cmd string) (*ssh.CommandResult, error) {
	s.executedCommands = append(s.executedCommands, cmd)

	if strings.HasPrefix(cmd, "bash -c ") {
		return &ssh.CommandResult{ExitCode: 0}, s.scriptErr
	}

	if cmd == hostPublicKeysCommand {
		if s.scan == nil {
			return &ssh.CommandResult{ExitCode: 0}, nil
		}

		return s.scan, nil
	}

	return s.result, s.err
}

// scripts returns the scripts the session ran.
func (s *hostKeySession) scripts() []string {
	var out []string

	for _, cmd := range s.executedCommands {
		if strings.HasPrefix(cmd, "bash -c ") {
			out = append(out, cmd)
		}
	}

	return out
}

func newHostKeyManager(session SSHClient, address string, dryRun bool) *Manager {
	m := newMinimalManager(newBaseConfig("lab", "pve"))
	m.options = &ProvisioningOptions{DryRun: dryRun}
	m.sshClient = session
	m.sshAddress = address

	return m
}

func TestRecordBastionHostKeyRecordsTheAcceptedEd25519Key(t *testing.T) {
	t.Parallel()

	accepted := testEd25519Signer(t, 11).PublicKey()
	session := &hostKeySession{accepted: accepted}

	err := newHostKeyManager(session, "", false).recordBastionHostKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	scripts := session.scripts()
	if len(session.executedCommands) != 2 || session.executedCommands[0] != hostPublicKeysCommand || len(scripts) != 1 {
		t.Fatalf("commands = %q, want the template key scan and then the record script", session.executedCommands)
	}

	if !strings.Contains(scripts[0], gossh.FingerprintSHA256(accepted)) {
		t.Fatal("the record script does not carry the accepted key's fingerprint")
	}
}

func TestRecordBastionHostKeyReadsAndProvesAnotherAcceptedKey(t *testing.T) {
	t.Parallel()

	hostECDSA := testECDSASigner(t)
	hostEd25519 := testEd25519Signer(t, 12)
	address := startHostKeyServer(t, hostECDSA, hostEd25519)

	session := &hostKeySession{
		accepted: hostECDSA.PublicKey(),
		result:   &ssh.CommandResult{ExitCode: 0, Stdout: authorizedLine(hostEd25519.PublicKey())},
	}

	err := newHostKeyManager(session, address, false).recordBastionHostKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	scripts := session.scripts()
	if len(scripts) != 1 || !strings.Contains(scripts[0], gossh.FingerprintSHA256(hostEd25519.PublicKey())) {
		t.Fatal("the record script does not carry the proved ed25519 key's fingerprint")
	}

	if strings.Contains(scripts[0], gossh.FingerprintSHA256(hostECDSA.PublicKey())) {
		t.Fatal("the record script carries the ECDSA key's fingerprint")
	}
}

func TestRecordBastionHostKeyRecordsNothingUnproven(t *testing.T) {
	t.Parallel()

	hostECDSA := testECDSASigner(t)
	address := startHostKeyServer(t, hostECDSA, testEd25519Signer(t, 13))
	reported := authorizedLine(testEd25519Signer(t, 14).PublicKey())

	for name, tc := range map[string]struct {
		session SSHClient
		address string
		code    string
	}{
		"no verified key": {
			session: &mockSSHClient{},
			code:    CodeBastionHostKeyUnverified,
		},
		"failed read": {
			session: &hostKeySession{accepted: hostECDSA.PublicKey(), err: errors.New("no such file")},
			address: address,
			code:    CodeBastionHostKeyReadFailed,
		},
		"mismatched proof key": {
			session: &hostKeySession{
				accepted: hostECDSA.PublicKey(),
				result:   &ssh.CommandResult{ExitCode: 0, Stdout: reported},
			},
			address: address,
			code:    CodeBastionHostKeyProofFailed,
		},
		"no address to prove at": {
			session: &hostKeySession{
				accepted: hostECDSA.PublicKey(),
				result:   &ssh.CommandResult{ExitCode: 0, Stdout: reported},
			},
			code: CodeBastionHostKeyProofFailed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := newHostKeyManager(tc.session, tc.address, false).recordBastionHostKey(t.Context())
			assertHostKeyCode(t, err, tc.code)

			if s, ok := tc.session.(*hostKeySession); ok && len(s.scripts()) != 0 {
				t.Fatal("a refusal ran the record script")
			}

			if m, ok := tc.session.(*mockSSHClient); ok && len(m.executedCommands) != 0 {
				t.Fatal("a refusal ran a command")
			}
		})
	}
}

func TestRecordBastionHostKeyReportsAFailedWrite(t *testing.T) {
	t.Parallel()

	session := &hostKeySession{
		accepted:  testEd25519Signer(t, 15).PublicKey(),
		scriptErr: errors.New("command failed with exit code 1"),
	}

	err := newHostKeyManager(session, "", false).recordBastionHostKey(t.Context())
	if err == nil {
		t.Fatal("a failed write was not reported")
	}
}

func TestRecordBastionHostKeyDoesNothingOnADryRun(t *testing.T) {
	t.Parallel()

	session := &hostKeySession{accepted: testEd25519Signer(t, 16).PublicKey()}

	err := newHostKeyManager(session, "", true).recordBastionHostKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if len(session.executedCommands) != 0 {
		t.Fatalf("a dry run ran %d commands", len(session.executedCommands))
	}
}

func TestReadHostPublicKey(t *testing.T) {
	t.Parallel()

	line := authorizedLine(testEd25519Signer(t, 8).PublicKey())

	session := &hostKeySession{result: &ssh.CommandResult{ExitCode: 0, Stdout: line}}

	got, err := readHostPublicKey(t.Context(), session, "/etc/ssh/ssh_host_ed25519_key.pub")
	if err != nil || got != line {
		t.Fatalf("readHostPublicKey = %q, %v", got, err)
	}

	if len(session.executedCommands) != 1 || session.executedCommands[0] != "cat /etc/ssh/ssh_host_ed25519_key.pub" {
		t.Fatalf("commands = %q", session.executedCommands)
	}

	for name, s := range map[string]*hostKeySession{
		"failed":    {err: errors.New("no such file")},
		"no result": {},
		"nonzero":   {result: &ssh.CommandResult{ExitCode: 1, Stdout: line}},
	} {
		if _, err := readHostPublicKey(t.Context(), s, "/etc/ssh/ssh_host_ed25519_key.pub"); err == nil {
			t.Errorf("%s: a failed read returned a key", name)
		}
	}
}

func TestProveHostKeyAcceptsOnlyTheReportedKey(t *testing.T) {
	t.Parallel()

	held := testEd25519Signer(t, 9)
	address := startHostKeyServer(t, testECDSASigner(t), held)

	err := proveHostKey(t.Context(), address, held.PublicKey())
	if err != nil {
		t.Fatalf("the held key was not proven: %v", err)
	}

	err = proveHostKey(t.Context(), address, testEd25519Signer(t, 10).PublicKey())
	if !errors.Is(err, errHostKeyNotProven) {
		t.Fatalf("another key = %v, want the host key check's refusal", err)
	}
}

func TestBastionEd25519HostKeyReadsTheLocalFileOnTheBastion(t *testing.T) {
	t.Parallel()

	ed := testEd25519Signer(t, 17).PublicKey()
	dir := t.TempDir()

	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	valid := write("valid.pub", authorizedLine(ed))

	m := newHostKeyManager(&LocalCommandExecutor{log: newTestLogger()}, "", false)

	got, err := m.bastionEd25519HostKey(t.Context(), valid, false)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got.Marshal(), ed.Marshal()) {
		t.Fatal("the local key is not the file's ed25519 key")
	}

	for name, path := range map[string]string{
		"empty":     write("empty.pub", ""),
		"ecdsa":     write("ecdsa.pub", authorizedLine(testECDSASigner(t).PublicKey())),
		"two keys":  write("two.pub", authorizedLine(ed)+authorizedLine(testEd25519Signer(t, 18).PublicKey())),
		"missing":   filepath.Join(dir, "missing.pub"),
		"not a key": write("garbage.pub", "ssh-ed25519 not-base64\n"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := m.bastionEd25519HostKey(t.Context(), path, false)
			assertHostKeyCode(t, err, CodeBastionHostKeyReadFailed)
		})
	}
}

// The record lands in the bloc's config tree, which vault_populate fills,
// so the phase runs after it in every list.
func TestPhaseLists_BastionHostKeyFollowsVaultPopulate(t *testing.T) {
	t.Parallel()

	m := newMinimalManager(newBaseConfig("bloc1", "aws"))

	for label, names := range map[string][]string{
		"sequential": sequentialPhaseNameOrder(m),
		"parallel":   parallelModePhaseNameOrder(m),
		"local":      localPhaseNameOrder(m),
	} {
		populate, record := indexOf(names, "vault_populate"), indexOf(names, "bastion_host_key")
		if populate < 0 || record < 0 || record < populate {
			t.Errorf("%s: vault_populate at %d, bastion_host_key at %d; want the record after populate", label, populate, record)
		}
	}
}
