package commands

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"golang.org/x/term"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultunseal"
)

var (
	errUnsealTerminal = errors.New("this command reads keys and answers only from a terminal, so run it in one (over ssh, that takes ssh -t)")
	errUnsealArgs     = errors.New("this command takes no arguments. It asks for each key itself. " +
		"If you typed a key on the command line, it is now in your shell's history, so remove it there")
	errUnsealNoNodes  = errors.New("no address of the vault's nodes is known on this host, so name each one with --node")
	errUnsealSilent   = errors.New("no node of the vault answers")
	errUnsealDeclined = errors.New("the certificate was not accepted, so no key was asked for")
	errUnsealCA       = errors.New("the CA certificate that is known for this vault did not sign the one that its nodes present, so no key was asked for. " +
		"If the vault's CA was replaced, name the new one with --ca")
	errUnsealMixed = errors.New("the nodes do not all present the same certificate, so there is no one fingerprint to compare. " +
		"Name the vault's CA certificate with --ca")
)

// vaultCATime is how long reading the CA from the bloc's vault may take. The
// vault is often the sealed one, and then the read fails.
const vaultCATime = 5 * time.Second

// vaultUnsealDeps are what vault unseal reads from its host and its person.
type vaultUnsealDeps struct {
	flagBloc func() string
	resolve  func() string

	// kit is the bloc's secrets backend, which names both the repository of
	// the vault's env and its instance group.
	kit func(bloc string) (string, error)

	// deployments is the directory of the deployment repositories, and
	// stateHome is ocfp's state home.
	deployments, stateHome string

	// nodes reads the addresses of a group's nodes from a manifest, and
	// targetURL the URL of a safe target.
	nodes     func(manifest, group string) ([]string, error)
	targetURL func(name string) (string, error)

	// blocCA reads the CA certificate of the vault whose secrets are at
	// base from the vault that holds the bloc's secrets.
	blocCA func(ctx context.Context, bloc, base string) ([]byte, error)

	// record reads the addresses of env's nodes from the record that the
	// vault that holds the bloc's secrets has of the last deploy. recordWait
	// is how long a run that opened a node waits for that vault to answer.
	record     func(ctx context.Context, bloc, env, kit string) ([]string, error)
	recordWait time.Duration

	// terminal reports whether standard input is a terminal. setEcho turns
	// its echo on or off, and drops unread input when it turns it on.
	// readHidden reads one line typed there.
	terminal   func() bool
	setEcho    func(on bool) error
	readHidden func(ctx context.Context) ([]byte, error)
}

// hostUnsealDeps are the deps on the host this runs on.
func hostUnsealDeps() vaultUnsealDeps {
	return vaultUnsealDeps{
		flagBloc: func() string { return viper.GetString("bloc") },
		resolve:  inventoryBloc,
		kit: func(bloc string) (string, error) {
			cfg, err := config.LoadWithParams("", bloc)
			if err != nil {
				return "", err
			}

			return cfg.SecretsBackendName(), nil
		},
		deployments: unsealDeployments(),
		stateHome:   config.StateHome(),
		nodes:       vaultunseal.ManifestNodes,
		targetURL:   vault.SafeTargetURL,
		blocCA:      readBlocCA,
		record:      readBlocNodes,
		recordWait:  recordWait,
		terminal:    func() bool { return term.IsTerminal(int(os.Stdin.Fd())) }, // #nosec G115 -- a file descriptor fits in int
		setEcho:     setTerminalEcho,
		readHidden:  readHiddenLine,
	}
}

// unsealDeployments is DEPLOYMENTS_DIR when the host sets it, and
// ~/ocfp/deployments otherwise.
func unsealDeployments() string {
	if dir := os.Getenv("DEPLOYMENTS_DIR"); dir != "" {
		return dir
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	return filepath.Join(home, "ocfp", "deployments")
}

// openBlocVault is a client of the vault that holds the bloc's secrets, once
// that vault says that it is open.
func openBlocVault(ctx context.Context, bloc string) (*vault.Client, error) {
	seal, err := vault.BlocSealStatus(ctx, bloc)
	if err != nil {
		return nil, err
	}

	if !seal.Initialized || seal.Sealed {
		return nil, errors.New("the bloc's vault is sealed")
	}

	return vault.NewClientForBloc(bloc)
}

// readBlocCA reads the certificate at base/certs/ca from the vault that holds
// the bloc's secrets.
func readBlocCA(ctx context.Context, bloc, base string) ([]byte, error) {
	client, err := openBlocVault(ctx, bloc)
	if err != nil {
		return nil, err
	}

	cert, err := vault.NewSafe(client).GetString(base+"/certs/ca", "certificate")
	if err != nil {
		return nil, err
	}

	return []byte(cert), nil
}

// readHiddenLine reads one line from the terminal with its echo off. The
// read can't be interrupted, so when ctx ends it is left behind, and the
// terminal is put back as it was before the read.
func readHiddenLine(ctx context.Context) ([]byte, error) {
	fd := int(os.Stdin.Fd()) // #nosec G115 -- a file descriptor fits in int

	before, err := term.GetState(fd)
	if err != nil {
		return nil, errUnsealTerminal
	}

	type line struct {
		text []byte
		err  error
	}

	read := make(chan line, 1)

	go func() {
		text, err := term.ReadPassword(fd)
		read <- line{text, err}
	}()

	select {
	case <-ctx.Done():
		_ = term.Restore(fd, before)

		return nil, context.Cause(ctx)
	case l := <-read:
		return l.text, l.err
	}
}

// newVaultUnsealCmd creates the vault unseal command.
func newVaultUnsealCmd(deps vaultUnsealDeps) *cobra.Command {
	var (
		nodes  []string
		caFile string
	)

	cmd := &cobra.Command{
		Use:   "unseal",
		Short: "Open every node of the bloc's sealed management vault",
		Long: `Open every node of the bloc's management vault with the key shares that
its holders type. It needs neither Genesis nor a vault that answers, so it
works after a deploy that stopped partway and after a power cut.

Run it on the bastion, in a terminal. It shows how each node is, and then it
asks for one unseal key at a time and gives it to every sealed node. Nothing
shows as you type. The nodes keep the keys they have taken, so the holders
can each run this command and give their own key, one after another.

A key is read only from the terminal. The command never takes one from an
argument, an environment variable, a file, or a pipe, and never writes one
anywhere. It keeps no log file.

A key is sent only to a node whose certificate the vault's own CA signed.
The command can keep a copy of that CA certificate on the bastion when it runs
while the vault is open, so run it once then, in a terminal. It shows the CA's
fingerprint and keeps the copy only when you compare it and type yes. Without
a copy, it shows the fingerprint of the nodes' certificate and asks you to
compare that one before it asks for a key. The copy belongs to the bastion's
own login, which is the one that 'ocfp ssh' uses, so log in as that user.

When a node's certificate or the CA that signed it has expired, the command
says which one and when. It then shows the fingerprint of the node's
certificate, and goes on only when you type yes. A certificate that another
CA signed is always refused.

The bastion keeps a list of the vault's nodes, which the jobs that create and
migrate the vault write. While the vault is sealed, the command goes by that
list and any manifest on the bastion. With neither, it knows only the node that
the bloc's safe target names. Once nodes are open, it reads the record of the
last deploy, which Genesis keeps in the vault, and goes on with any node that
it had missed. When it can't read the record or the bastion's list, it can't
tell whether the vault has other nodes. It then says which ones it checked and
exits 1, and you name every node with --node.

The inception vault isn't opened this way. 'ocfp vault start' opens it.

The command exits 0 when every node of the vault, or every one that you named,
is open. It also exits 0 when you gave a key and the nodes only wait for more
of them, and then it says that the vault is not open yet and which nodes still
wait. It exits 1 otherwise, and also when it knows only the safe target's node
or can't read the bastion's list.`,
		Example: `  ocfp vault unseal
  ocfp vault unseal --bloc lab
  ocfp vault unseal --node 10.0.0.5 --node 10.0.1.5 --node 10.0.2.5 --ca ca.pem`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return errUnsealArgs
			}

			return nil
		},
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runVaultUnseal(cmd, deps, nodes, caFile)
		},
	}

	cmd.Flags().StringSliceVar(&nodes, "node", nil, "address of a vault node, once for each one (default: the ones that this host and the vault know of)")
	cmd.Flags().StringVar(&caFile, "ca", "", "file with the vault's CA certificate (default: the copy that this host keeps)")

	return cmd
}

// runVaultUnseal finds the nodes, settles how to trust them, and opens them.
func runVaultUnseal(cmd *cobra.Command, deps vaultUnsealDeps, named []string, caFile string) error {
	bloc, err := accessBloc(nil, deps.flagBloc, deps.resolve)
	if err != nil {
		return err
	}

	// The CLI ends a run cleanly on an interrupt and on a termination signal.
	// A lost connection and a quit would otherwise leave the echo off.
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()

	// The hidden read turns the echo off only for itself, and a key that is
	// pasted or typed before its prompt would show. So the echo is off for
	// the whole run.
	if deps.terminal() {
		err = deps.setEcho(false)
		if err != nil {
			return fmt.Errorf("the terminal's echo cannot be turned off: %w", err)
		}

		defer func() { _ = deps.setEcho(true) }()
	}

	list, err := unsealNodes(ctx, deps, bloc, named)
	if err != nil {
		return err
	}

	for {
		var again bool

		list, again, err = unsealOnce(ctx, cmd, deps, bloc, list, caFile)
		if !again {
			return err
		}
	}
}

// unsealOnce settles how to trust the nodes of list and opens them. It
// reports true, with the vault's own list, when that names other nodes than
// list does, so that the caller goes on with those.
func unsealOnce(ctx context.Context, cmd *cobra.Command, deps vaultUnsealDeps, bloc string, list unsealList, caFile string) (unsealList, bool, error) {
	out := cmd.OutOrStdout()
	u := unsealTrust{deps: deps, bloc: bloc, addrs: list.addrs, in: cmd.InOrStdin(), out: out}

	err := u.settle(ctx, caFile)
	if err != nil {
		return list, false, err
	}

	if list.record != nil {
		list = u.fit(ctx, list)
	}

	_, _ = fmt.Fprintln(out, list.title(bloc))

	ask := func(ctx context.Context, prompt string) ([]byte, error) {
		if !deps.terminal() {
			return nil, errUnsealTerminal
		}

		err := u.confirm(ctx)
		if err != nil {
			return nil, err
		}

		_, _ = fmt.Fprint(out, prompt)

		defer func() { _, _ = fmt.Fprintln(out) }()

		return deps.readHidden(ctx)
	}

	res, err := vaultunseal.Run(ctx, &u, list.addrs, ask, out)
	if ctx.Err() != nil || (err != nil && !errors.Is(err, vaultunseal.ErrNotOpen)) {
		return list, false, err
	}

	if list.record == nil && res.Open > 0 {
		found, again, rerr := list.recheck(ctx, deps, bloc, res, out)
		if rerr != nil {
			return list, false, rerr
		}

		if again {
			return found, true, nil
		}

		list = found
	}

	u.keepNodes(list, res)

	if err == nil {
		err = list.ending(res, out)
	}

	// While the trust is unchecked, only the CA of a vault whose every node
	// here is open is worth a person's question.
	if res.Whole() || !u.unchecked {
		err = errors.Join(err, u.keep(ctx))
	}

	return list, false, err
}

// ending says how a run ended that left no node waiting for anything but
// further keys.
func (l unsealList) ending(res vaultunseal.Result, out io.Writer) error {
	person := l.from == listFromPerson

	if !res.Whole() {
		open := "Not every node of the vault is open yet."

		switch {
		case person:
			open = "Not every node that you named is open yet."
		case res.Open == 0:
			open = "The vault is not open yet."
		}

		_, _ = fmt.Fprintln(out, open)

		if !person && (l.from == listFromTarget || l.broken != nil) {
			return l.unsure()
		}

		return nil
	}

	switch {
	case person:
		if missed := l.missed(); len(missed) > 0 {
			return fmt.Errorf("the nodes that you named are open, but the vault's own record also names %s. Name every node of the vault with --node", strings.Join(missed, ", "))
		}

		_, _ = fmt.Fprintln(out, "Every node that you named is open.")

		return nil
	case l.record == nil || l.broken != nil:
		return l.unsure()
	}

	_, _ = fmt.Fprintln(out, "Every node is open.")

	return nil
}

// unsealKit is the bloc's secrets backend. The bloc's config can be the
// thing that is broken on the day this runs, and then the backend is the one
// in this host's list of the vault's nodes, or the one that has a manifest of
// the vault's last deploy.
func unsealKit(deps vaultUnsealDeps, bloc string) string {
	name, err := deps.kit(bloc)
	if err == nil && name != "" {
		return name
	}

	kept, err := vaultunseal.KeptNodes(deps.stateHome, bloc+vault.MgmtTargetSuffix)
	if err == nil {
		return kept.Kit
	}

	for _, kit := range []string{"openbao", "vault"} {
		_, err = deps.nodes(unsealManifest(deps, kit, bloc+vault.MgmtTargetSuffix), kit)
		if err == nil {
			return kit
		}
	}

	return "openbao"
}

// nodeAddress is the host and port that a --node flag names.
func nodeAddress(name string) (string, error) {
	if ip := net.ParseIP(name); ip != nil {
		return net.JoinHostPort(ip.String(), vaultunseal.APIPort), nil
	}

	if strings.ContainsAny(name, "/@ ") || name == "" {
		return "", errors.New("--node takes a host name or an IP address, with a port only when it is not 443")
	}

	host, port, err := net.SplitHostPort(name)
	if err != nil {
		return net.JoinHostPort(name, vaultunseal.APIPort), nil //nolint:nilerr // a name with no port is one
	}

	return net.JoinHostPort(host, port), nil
}

// presented is what the node at addr presented, its own certificate first.
type presented struct {
	addr  string
	certs []*x509.Certificate
}

// unsealTrust settles how a run tells the vault's nodes from anything else at
// their addresses, and talks to the nodes on those terms.
type unsealTrust struct {
	deps  vaultUnsealDeps
	bloc  string
	addrs []string
	in    io.Reader
	out   io.Writer

	// client talks to the nodes that the run trusts so far.
	client *vaultunseal.Client

	// unchecked says that this trust is good for reading a seal and not for
	// giving a key, because nothing but the vault's own word vouches for it.
	unchecked bool

	// certs are the certificates that each node that answered presented.
	certs []presented

	// expired is why the vault's CA no longer vouches for a node that it
	// signed for, when the CA is only the vault's own word.
	expired error

	// known says that the CA came from this host's copy.
	known bool

	// named is the CA certificate that the person named.
	named []byte
}

func (u *unsealTrust) env() string { return u.bloc + vault.MgmtTargetSuffix }

// Seal reads the seal of the node at addr.
func (u *unsealTrust) Seal(ctx context.Context, addr string) (vaultunseal.Seal, error) {
	return u.client.Seal(ctx, addr) //nolint:wrapcheck // the run words the node's failure
}

// Unseal gives share to the node at addr, and refuses to while no person and
// no CA that this host knew before has vouched for the node.
func (u *unsealTrust) Unseal(ctx context.Context, addr string, share []byte) (vaultunseal.Seal, error) {
	if u.unchecked {
		return vaultunseal.Seal{}, vaultunseal.ErrUntrusted
	}

	return u.client.Unseal(ctx, addr, share) //nolint:wrapcheck // the run words the node's failure
}

// settle settles which nodes the run trusts. The CA in caFile decides alone
// when it is named, and so does the copy that this host keeps. Without
// either, it is the CA in the bloc's vault if that is open, and otherwise a
// person who compares the fingerprint.
//
// The CA in the vault never overrules the kept one, and it never gets a key by
// itself. The vault is often read over a link that checks no certificate, so
// an impostor could answer for the vault too. That CA is enough to read the
// nodes' seals, which are public, and a person compares the fingerprint before
// the first key.
func (u *unsealTrust) settle(ctx context.Context, caFile string) error {
	for _, addr := range u.addrs {
		certs, err := vaultunseal.Certificates(ctx, addr)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}

		if err == nil && len(certs) > 0 {
			u.certs = append(u.certs, presented{addr: addr, certs: certs})
		}
	}

	if len(u.certs) == 0 {
		return errUnsealSilent
	}

	if caFile != "" {
		ca, err := os.ReadFile(caFile) //nolint:gosec // the person names their own file
		if err != nil {
			return fmt.Errorf("read the CA certificate: %w", err)
		}

		trust, err := vaultunseal.TrustCA(ca)
		if err != nil {
			return fmt.Errorf("%s: %w", caFile, err)
		}

		u.named = ca

		return u.adopt(ctx, trust)
	}

	ca, err := vaultunseal.KeptCA(u.deps.stateHome, u.env())
	u.known = !errors.Is(err, os.ErrNotExist)

	if !u.known {
		u.unchecked = true

		ca, err = u.vaultCA(ctx)
		if err != nil {
			return u.confirm(ctx)
		}
	}

	if err != nil {
		return fmt.Errorf("%w, so name the vault's CA certificate with --ca", err)
	}

	trust, err := vaultunseal.TrustCA(ca)
	if err != nil {
		return errUnsealCA
	}

	return u.adopt(ctx, trust)
}

// fit is the list by the vault's own record, once the run trusts some nodes.
// Whether a node of the vault answers at an address is for that trust to say.
func (u *unsealTrust) fit(ctx context.Context, l unsealList) unsealList {
	l = l.fit(func(addr string) bool {
		_, err := u.Seal(ctx, addr)

		return err != nil
	}, u.out)

	u.addrs = l.addrs
	u.certs = slices.DeleteFunc(u.certs, func(n presented) bool { return !slices.Contains(l.addrs, n.addr) })

	return l
}

// adopt has the run trust the nodes that trust accepts. One is enough to go
// on, because Run checks each node again and gives no key to one that fails.
//
// A certificate that the CA signed and that has expired since is trusted only
// once a person has compared it, and then only that certificate is.
func (u *unsealTrust) adopt(ctx context.Context, trust vaultunseal.Trust) error {
	var (
		accepted, early bool
		expired         []presented
		why             []error
	)

	for _, n := range u.certs {
		err := trust(n.certs)

		var e *vaultunseal.ExpiredError

		switch {
		case err == nil:
			accepted = true
		case errors.As(err, &e):
			expired, why = append(expired, n), append(why, e)
		case errors.Is(err, vaultunseal.ErrTooEarly):
			early = true
		}
	}

	switch {
	case len(expired) > 0 && u.unchecked:
		u.expired = why[0]

		return u.confirm(ctx)
	case !accepted && len(expired) == 0 && early:
		return fmt.Errorf("no key was asked for, because a node cannot be checked: %w", vaultunseal.ErrTooEarly)
	case !accepted && len(expired) == 0:
		return errUnsealCA
	}

	var pins []vaultunseal.Trust

	for i, n := range expired {
		if slices.ContainsFunc(pins, func(pin vaultunseal.Trust) bool { return pin(n.certs) == nil }) {
			continue
		}

		err := u.confirmExpired(ctx, n.certs[0], expired, why[i])
		if err != nil {
			return err
		}

		pins = append(pins, vaultunseal.TrustCertificate(sha256.Sum256(n.certs[0].Raw)))
	}

	u.client = vaultunseal.NewClient(func(certs []*x509.Certificate) error {
		if slices.ContainsFunc(pins, func(pin vaultunseal.Trust) bool { return pin(certs) == nil }) {
			return nil
		}

		return trust(certs)
	})

	return nil
}

// confirmExpired has a person compare the fingerprint of leaf, which the CA
// that this run trusts signed, and which is out of date for the reason why.
func (u *unsealTrust) confirmExpired(ctx context.Context, leaf *x509.Certificate, nodes []presented, why error) error {
	if !u.deps.terminal() {
		return fmt.Errorf("a person has to compare a node's certificate, because %w: %w", why, errUnsealTerminal)
	}

	var addrs []string

	for _, n := range nodes {
		if n.certs[0].Equal(leaf) {
			addrs = append(addrs, n.addr)
		}
	}

	_, _ = fmt.Fprintf(u.out, `The vault's CA signed for the node at each of these addresses, and the node is
out of date, because %v:

  %s

Its certificate has this SHA-256 fingerprint:

  %s

Compare it with one that you have from before. Whoever holds this certificate's
key gets every key that you type, and an old one may have passed to somebody
else. Type yes to go on: `, why, strings.Join(addrs, "\n  "), unsealFingerprint(leaf))

	yes, err := u.answeredYes(ctx)
	if err != nil {
		return err
	}

	if !yes {
		return errUnsealDeclined
	}

	return nil
}

// signedFor reports whether trust's CA signed for a node, whether or not a
// certificate has expired since.
func (u *unsealTrust) signedFor(trust vaultunseal.Trust) bool {
	return slices.ContainsFunc(u.certs, func(n presented) bool {
		err := trust(n.certs)

		var e *vaultunseal.ExpiredError

		return err == nil || errors.As(err, &e)
	})
}

// vouching returns the certificates of ca that signed for a node by themselves.
// Any other one beside them would let its owner stand in for a node later.
func (u *unsealTrust) vouching(ca []byte) []byte {
	var out []byte

	for block, rest := pem.Decode(ca); block != nil; block, rest = pem.Decode(rest) {
		one := pem.EncodeToMemory(block)

		trust, err := vaultunseal.TrustCA(one)
		if err == nil && u.signedFor(trust) {
			out = append(out, one...)
		}
	}

	return out
}

// vaultCA reads the CA from the bloc's vault.
func (u *unsealTrust) vaultCA(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, vaultCATime)
	defer cancel()

	base := "secret/" + strings.ReplaceAll(u.env(), "-", "/") + "/" + unsealKit(u.deps, u.bloc)

	return u.deps.blocCA(ctx, u.bloc, base)
}

// confirm has a person compare the fingerprint of the nodes' certificate when
// nothing else has vouched for them. From then on the run trusts only a node
// that presents that certificate.
func (u *unsealTrust) confirm(ctx context.Context) error {
	if !u.unchecked {
		return nil
	}

	if len(u.certs) == 0 {
		return errUnsealSilent
	}

	leaf := u.certs[0].certs[0]

	for _, n := range u.certs {
		if !n.certs[0].Equal(leaf) {
			return errUnsealMixed
		}
	}

	var outdated string

	if u.expired != nil {
		outdated = fmt.Sprintf("The node that presents it is out of date, because %v.\n\n", u.expired)
	}

	switch {
	case !u.deps.terminal() && u.expired != nil:
		return fmt.Errorf("a person has to compare a node's certificate, because %w: %w", u.expired, errUnsealTerminal)
	case !u.deps.terminal():
		return errUnsealTerminal
	}

	_, _ = fmt.Fprintf(u.out, `This host has no copy of the vault's CA certificate, so it cannot tell whether
these addresses are the vault's nodes:

  %s

They present a certificate with this SHA-256 fingerprint:

  %s

%sCompare it with one that you have from before. Whoever holds this certificate's
key gets every key that you type. Type yes to go on: `, strings.Join(u.addrs, "\n  "), unsealFingerprint(leaf), outdated)

	yes, err := u.answeredYes(ctx)
	if err != nil {
		return err
	}

	if !yes {
		return errUnsealDeclined
	}

	u.unchecked, u.client = false, vaultunseal.NewClient(vaultunseal.TrustCertificate(sha256.Sum256(leaf.Raw)))

	return nil
}

// answeredYes reads the answer to a question that is on the screen, with the
// echo on while the person types it.
func (u *unsealTrust) answeredYes(ctx context.Context) (bool, error) {
	err := u.deps.setEcho(true)
	if err != nil {
		return false, fmt.Errorf("the terminal's echo cannot be turned on: %w", err)
	}

	answer, err := readAnswer(ctx, u.in)
	if err != nil {
		return false, err
	}

	err = u.deps.setEcho(false)
	if err != nil {
		return false, fmt.Errorf("the terminal's echo cannot be turned off: %w", err)
	}

	return answer == "yes", nil
}

// readAnswer reads a person's answer from in. The read can't be interrupted,
// so when ctx ends it is left behind.
func readAnswer(ctx context.Context, in io.Reader) (string, error) {
	answer := make(chan string, 1)

	go func() { answer <- readLine(in) }()

	select {
	case <-ctx.Done():
		return "", context.Cause(ctx)
	case a := <-answer:
		return a, nil
	}
}

// keep keeps the vault's CA certificate on this host for the next time the
// vault is sealed. A run that could not is still a good one, so it says so
// and goes on. Only an interrupt at its question is an error.
func (u *unsealTrust) keep(ctx context.Context) error {
	if u.known {
		return nil
	}

	ca, keep := u.named, vaultunseal.ReplaceCA

	if ca == nil {
		var err error

		ca, err = u.vaultCA(ctx)
		if err != nil {
			return nil //nolint:nilerr // the nodes are open, and there is no CA to keep
		}

		ca = u.vouching(ca)
		if len(ca) == 0 {
			return nil
		}

		ca, err = vaultunseal.CurrentCAs(ca)
		if err != nil {
			u.notKept(err)

			return nil
		}

		yes, err := u.confirmCA(ctx, ca)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}

		if err != nil || !yes {
			_, _ = fmt.Fprintln(u.out, "This host keeps no copy of the vault's CA certificate, because nobody confirmed its fingerprint. "+
				"To keep one, run this command again in a terminal while every node is open.")

			return nil //nolint:nilerr // the nodes are open all the same
		}

		keep = vaultunseal.KeepCA
	}

	err := keep(u.deps.stateHome, u.env(), ca)
	if err != nil {
		u.notKept(err)

		return nil
	}

	_, _ = fmt.Fprintln(u.out, "This host now keeps the vault's CA certificate, so the next run can check the nodes on its own.")

	return nil
}

func (u *unsealTrust) notKept(why error) {
	_, _ = fmt.Fprintf(u.out, "The vault's CA certificate could not be kept for the next time: %v\n", why)
}

// confirmCA has a person compare the fingerprint of the CA that the vault gave,
// when no person has compared anything in this run. Every later run trusts the
// kept CA by itself, and whoever answers for the vault could have given one of
// their own.
func (u *unsealTrust) confirmCA(ctx context.Context, ca []byte) (bool, error) {
	if !u.unchecked {
		return true, nil
	}

	if !u.deps.terminal() {
		return false, nil
	}

	var prints []string

	for block, rest := pem.Decode(ca); block != nil; block, rest = pem.Decode(rest) {
		sum := sha256.Sum256(block.Bytes)
		prints = append(prints, hex.EncodeToString(sum[:]))
	}

	_, _ = fmt.Fprintf(u.out, `
This host has no copy of the vault's CA certificate. The vault gave one with this
SHA-256 fingerprint:

  %s

Compare it with one that you have from before, and not with one that you read
from the vault just now. From now on this host trusts every node that this CA
signs for. Type yes to keep it: `, strings.Join(prints, "\n  "))

	return u.answeredYes(ctx)
}

// unsealFingerprint is the SHA-256 fingerprint of cert, as vault certificates
// prints it.
func unsealFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)

	return hex.EncodeToString(sum[:])
}

// readLine reads one line from in and nothing past it, so what follows is
// still there for the hidden prompt.
func readLine(in io.Reader) string {
	var (
		line []byte
		b    [1]byte
	)

	for len(line) < 64 {
		n, err := in.Read(b[:])
		if n == 1 {
			if b[0] == '\n' {
				break
			}

			line = append(line, b[0])
		}

		if err != nil {
			break
		}
	}

	return strings.TrimSpace(string(line))
}
