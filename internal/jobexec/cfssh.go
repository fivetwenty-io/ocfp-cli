package jobexec

import (
	"context"
	"crypto/md5"  //nolint:gosec // the cf CLI accepts an MD5 host key fingerprint, and the job matches what the API publishes
	"crypto/sha1" //nolint:gosec // the cf CLI accepts a SHA-1 host key fingerprint, and the job matches what the API publishes
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"strings"

	cryptossh "golang.org/x/crypto/ssh"
)

// The lengths of the host key fingerprints that the CF API publishes, in
// the forms the cf CLI accepts: SHA-256 in padded base64, and SHA-1 and MD5
// as colon-separated hex.
const (
	sshFingerprintSHA256 = 44
	sshFingerprintSHA1   = 59
	sshFingerprintMD5    = 47
)

// cfSSHCommand is what the smoke test runs inside the app.
const cfSSHCommand = "echo ok && hostname"

// errHostKeyMismatch is a host key that does not match the fingerprint the
// CF API publishes.
var errHostKeyMismatch = errors.New("the ssh proxy's host key does not match the fingerprint the CF API publishes")

// hostKeyMatches reports whether key has the fingerprint want, in any form
// the cf CLI accepts. A fingerprint of another length never matches.
func hostKeyMatches(key cryptossh.PublicKey, want string) bool {
	raw := key.Marshal()

	switch len(want) {
	case sshFingerprintSHA256:
		sum := sha256.Sum256(raw)

		return base64.StdEncoding.EncodeToString(sum[:]) == want
	case sshFingerprintSHA1:
		sum := sha1.Sum(raw) //nolint:gosec // see the import

		return strings.EqualFold(colonHex(sum[:]), want)
	case sshFingerprintMD5:
		sum := md5.Sum(raw) //nolint:gosec // see the import

		return strings.EqualFold(colonHex(sum[:]), want)
	}

	return false
}

// colonHex writes b as hex pairs joined by colons.
func colonHex(b []byte) string {
	parts := make([]string, len(b))
	for i, c := range b {
		parts[i] = fmt.Sprintf("%02x", c)
	}

	return strings.Join(parts, ":")
}

// cfSSHCheck dials the ssh proxy at addr through dial, as user with the
// one-time code as its password, checks the proxy's host key against
// fingerprint, and runs cfSSHCommand. It returns what the command printed.
// The code is never logged or kept.
func cfSSHCheck(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), addr, user, code, fingerprint string) (string, error) {
	cfg := &cryptossh.ClientConfig{
		User: user,
		Auth: []cryptossh.AuthMethod{cryptossh.Password(code)},
		HostKeyCallback: func(_ string, _ net.Addr, key cryptossh.PublicKey) error {
			if !hostKeyMatches(key, fingerprint) {
				return errHostKeyMismatch
			}

			return nil
		},
		Timeout: cfDialTimeout,
	}

	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("dial the ssh proxy: %w", err)
	}

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	c, chans, reqs, err := cryptossh.NewClientConn(conn, addr, cfg)
	if err != nil {
		_ = conn.Close()

		return "", fmt.Errorf("open ssh to the app: %w", err)
	}

	client := cryptossh.NewClient(c, chans, reqs)
	defer func() { _ = client.Close() }()

	sess, err := client.NewSession()
	if err != nil {
		return "", fmt.Errorf("open an ssh session in the app: %w", err)
	}

	defer func() { _ = sess.Close() }()

	out, err := sess.CombinedOutput(cfSSHCommand)
	if err != nil {
		return "", fmt.Errorf("run %q in the app: %w", cfSSHCommand, err)
	}

	return string(out), nil
}
