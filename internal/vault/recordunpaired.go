package vault

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hashicorp/vault/api"
	"golang.org/x/term"
)

// certificateWait bounds how long the look at the management vault's
// certificate may take.
const certificateWait = 15 * time.Second

var (
	// ErrRecordNeedsPerson is returned when a record without an inception vault
	// to compare with is asked for by anything but a person at a terminal.
	ErrRecordNeedsPerson = errors.New("the bloc has no inception vault to compare with, so a person has to confirm the management vault at a terminal")

	// ErrRecordNotConfirmed is returned when the person did not answer yes.
	ErrRecordNotConfirmed = errors.New("the management vault was not confirmed, so nothing was recorded")

	// ErrInceptionDataLeft is returned when the bloc has no inception target
	// while the inception vault's data is still on this host.
	ErrInceptionDataLeft = errors.New("the bloc's inception vault still has its data on this host, although it has no safe target")

	// ErrMgmtVaultNotTLS is returned when the management vault's target has
	// no https address, so there is no certificate to confirm.
	ErrMgmtVaultNotTLS = errors.New("the management vault's safe target has no https address")

	// ErrNoBlocConfig is returned when the management vault holds no config of
	// the bloc, so it is empty or it is another bloc's.
	ErrNoBlocConfig = errors.New("the vault holds no config of the bloc")

	// ErrVaultCertificateChanged is returned when the vault answers with
	// another certificate than the one that was confirmed.
	ErrVaultCertificateChanged = errors.New("the vault answered with another certificate than the one that was confirmed")
)

// personAtTerminal reports whether a person can read the question and answer
// it. A job has no terminal, and /dev/null does not count as one.
//
//nolint:gochecknoglobals // intentional seam for testing, mirrors stdinIsTerminal
var personAtTerminal = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd())) // #nosec G115 -- a file descriptor fits in int
}

// inceptionTarget returns the address that ~/.saferc names for the bloc's
// inception vault, and whether it names one, with or without a token. A file
// that cannot be read is an error.
func inceptionTarget(bloc string) (string, bool, error) {
	cfg, err := loadSafeConfig()
	if err != nil {
		return "", false, err
	}

	target, ok := cfg.Vaults[bloc+InceptionTargetSuffix]

	return target.URL, ok, nil
}

// inceptionVaultGone reports whether the inception vault that a safe target
// names at address is gone, which leaves nothing to compare. Neither retiring
// that vault nor removing it takes its target away. It is gone only when the
// address is this host's own, the host holds no data of it, and the port
// refuses a connection. Any other answer leaves it in place.
func inceptionVaultGone(ctx context.Context, bloc, address string) (bool, error) {
	u, err := url.Parse(address)
	if err != nil || u.Port() == "" {
		return false, nil //nolint:nilerr // an address that says nothing does not show that the vault is gone
	}

	if ip := net.ParseIP(u.Hostname()); u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return false, nil
	}

	held, err := inceptionDataHeld(bloc)
	if err != nil || held {
		return false, err
	}

	dialer := net.Dialer{Timeout: certificateWait} //nolint:exhaustruct // the rest keeps its defaults

	conn, err := dialer.DialContext(ctx, "tcp", u.Host)
	if err == nil {
		_ = conn.Close()
	}

	return errors.Is(err, syscall.ECONNREFUSED), nil
}

// recordUnpaired records that the bloc's secrets live in its management
// vault when there is no inception vault left to compare it with, as on a
// host that lost ocfp's state. A person confirms the vault by its address and
// its certificate, because the safe target may check no certificate. Only
// then does the vault get the target's token, and only over that certificate,
// to show that it holds the bloc's config. Nothing but the record is written.
// stale is the address of an inception target whose vault is gone, or empty.
func (m *Manager) recordUnpaired(ctx context.Context, stale string, dryRun bool) error {
	recorded, err := m.recorded()
	if err != nil {
		return err
	}

	if recorded {
		m.tell("The bloc's secrets are already recorded as being in its management vault, so there is nothing to do.")

		return nil
	}

	err = refuseInceptionData(m.blocName)
	if err != nil {
		return err
	}

	if !personAtTerminal() {
		return ErrRecordNeedsPerson
	}

	target := m.blocName + MgmtTargetSuffix

	address, token, skipVerify, err := readSafeConfigTarget(target)
	if err != nil {
		return err
	}

	leaf, err := vaultCertificate(ctx, address)
	if err != nil {
		return err
	}

	if !m.confirmMgmtVault(target, address, stale, leaf, skipVerify) {
		return ErrRecordNotConfirmed
	}

	client, err := NewClient(&Config{Address: address, Token: token, TLSSkip: skipVerify, leaf: &leaf}) //nolint:exhaustruct // a target's client needs no more
	if err != nil {
		return fmt.Errorf("failed to create a client for %s: %w", target, err)
	}

	defer func() { _ = client.Close() }()

	base := path.Join(SecretPrefix, ConfigPrefix, m.blocName)
	held := 0

	err = WalkKeys(ctx, NewSafe(client), base, func(string, map[string]any) error {
		held++

		return nil
	})
	if err != nil {
		return fmt.Errorf("the token of %s cannot read the bloc's config: %w", target, err)
	}

	if held == 0 {
		return fmt.Errorf("%w: %s has nothing under %s", ErrNoBlocConfig, target, base)
	}

	if dryRun {
		m.tell(fmt.Sprintf("[DRY RUN] %s holds the bloc's config at %d paths, so a real run would record it.", target, held))

		return nil
	}

	err = RecordBlocVaultMigrated(m.blocName)
	if err != nil {
		return err
	}

	m.tell(fmt.Sprintf("%s holds the bloc's config at %d paths. It is now recorded as the owner of the bloc's secrets.", target, held))

	return nil
}

// refuseInceptionData refuses a bloc whose inception vault still has its data
// on this host, since that vault may own the bloc's secrets and can be
// compared once it runs.
func refuseInceptionData(bloc string) error {
	held, err := inceptionDataHeld(bloc)
	if err != nil || !held {
		return err
	}

	return fmt.Errorf("%w; ocfp vault start --bloc %s brings it back, and then this command compares the two vaults", ErrInceptionDataLeft, bloc)
}

// inceptionDataHeld reports whether this host holds the data of the bloc's
// inception vault.
func inceptionDataHeld(bloc string) (bool, error) {
	db, err := localInceptionVaultDB(bloc)
	if err != nil {
		return false, err
	}

	_, err = os.Lstat(filepath.Dir(db))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("look for the inception vault's data: %w", err)
	}

	return true, nil
}

// vaultCertificate returns the SHA-256 fingerprint of the certificate the
// vault at address presents. It sends the vault nothing.
func vaultCertificate(ctx context.Context, address string) ([sha256.Size]byte, error) {
	var none [sha256.Size]byte

	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return none, ErrMgmtVaultNotTLS
	}

	port := u.Port()
	if port == "" {
		port = "443"
	}

	ctx, cancel := context.WithTimeout(ctx, certificateWait)
	defer cancel()

	//nolint:exhaustruct,gosec // a person checks the certificate that this reads
	dialer := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, ServerName: u.Hostname()}}

	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return none, fmt.Errorf("read the certificate of the management vault: %w", err)
	}

	defer func() { _ = conn.Close() }()

	tlsConn, ok := conn.(*tls.Conn)
	if !ok || len(tlsConn.ConnectionState().PeerCertificates) == 0 {
		return none, errNoPeerCertificate
	}

	return sha256.Sum256(tlsConn.ConnectionState().PeerCertificates[0].Raw), nil
}

// pinLeaf has the client of c accept only the certificate with the
// fingerprint leaf, on top of what the client checks already.
func pinLeaf(c *api.Config, leaf [sha256.Size]byte) error {
	transport, ok := c.HttpClient.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		return fmt.Errorf("%w %T", errPinTransport, c.HttpClient.Transport)
	}

	transport.TLSClientConfig.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errNoPeerCertificate
		}

		if !isLeaf(cs.PeerCertificates[0], leaf) {
			return ErrVaultCertificateChanged
		}

		return nil
	}

	return nil
}

func isLeaf(cert *x509.Certificate, leaf [sha256.Size]byte) bool {
	return sha256.Sum256(cert.Raw) == leaf
}

// confirmMgmtVault shows the person which vault would be recorded and asks for
// a yes. Anything else is a no. It also names the address of a stale inception
// target, since only the person knows of a vault that runs somewhere else.
func (m *Manager) confirmMgmtVault(target, address, stale string, leaf [sha256.Size]byte, skipVerify bool) bool {
	checked := "The safe target checks this certificate against the CAs this host trusts."
	if skipVerify {
		checked = "The safe target does not check this certificate, so only you can."
	}

	if stale != "" {
		_, _ = fmt.Fprintf(os.Stderr, `
The safe target %s still names a vault at %s, but nothing answers
there and its data is not on this host. If that vault still runs or is kept
somewhere else, answer no and compare the two vaults first.
`, m.blocName+InceptionTargetSuffix, stale)
	}

	_, _ = fmt.Fprintf(os.Stderr, `
The bloc %s has no inception vault to compare with. This records its
management vault as the owner of its secrets, and every later command reads
them there.

  target       %s
  address      %s
  certificate  SHA-256 %s

%s
Compare the fingerprint with the certificate on one of the vault's nodes.

Is this the bloc's management vault? Type 'yes' to record it: `,
		m.blocName, target, address, fingerprintText(leaf), checked)

	confirmed := readYes()

	m.logger.Infow("Asked whether this is the bloc's management vault", "target", target, "confirmed", confirmed)

	return confirmed
}

// fingerprintText writes a fingerprint the way openssl x509 -fingerprint does.
func fingerprintText(leaf [sha256.Size]byte) string {
	pairs := make([]string, 0, len(leaf))
	for _, b := range leaf {
		pairs = append(pairs, fmt.Sprintf("%02X", b))
	}

	return strings.Join(pairs, ":")
}
