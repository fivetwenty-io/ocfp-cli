package bastion

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/user"
	"sort"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	firstrunready "github.com/fivetwenty-io/ocfp-cli/internal/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// Refusal codes of the deployment CA's lookup.
const (
	// CodeDeploymentCANotFound reports that no deployment's exodus data
	// names the managing system's address beside a deployment CA.
	CodeDeploymentCANotFound = "FIRST_RUN_DEPLOYMENT_CA_NOT_FOUND"
	// CodeDeploymentCAAmbiguous reports that several deployments' exodus
	// data name the managing system's address beside a deployment CA.
	CodeDeploymentCAAmbiguous = "FIRST_RUN_DEPLOYMENT_CA_AMBIGUOUS"
	// CodeTermsDeclined reports an operator who didn't accept the ACME
	// directory's terms when the bloc build asked.
	CodeTermsDeclined = "FIRST_RUN_TERMS_DECLINED"
)

// The exodus keys the lookup reads.
const (
	// exodusKeyURL is the managing system's public address.
	exodusKeyURL = "url"
	// ExodusKeyDeploymentCA is the certificate of the deployment's own CA,
	// which signs the certificate the managing system serves until its
	// public one arrives.
	ExodusKeyDeploymentCA = "deployment_ca_certificate"
)

// exodusRoot is where Genesis keeps every deployment's exodus data, as
// exodusRoot/<env>/<kit>.
const exodusRoot = vault.SecretPrefix + "/exodus"

// exodusVault is the part of the vault the lookup needs. Safe implements
// it.
type exodusVault interface {
	GetAll(path string) (map[string]interface{}, error)
	List(path string) ([]string, error)
}

// DeploymentCA finds the deployment whose exodus data names address's
// origin as its url and holds a deployment CA, and returns that CA's PEM
// text. It refuses with CodeDeploymentCANotFound when no deployment
// matches and CodeDeploymentCAAmbiguous when several do. Refusals name
// exodus paths and keys, never their values.
func DeploymentCA(store vault.FirstRunVault, address string) (string, error) {
	want, ok := originOf(address)
	if !ok {
		return "", &firstrun.Error{Code: firstrunready.CodeAddressInvalid, Detail: "the managing system's address is not an https address with a host"}
	}

	exodus, ok := store.(exodusVault)
	if !ok {
		return "", &firstrun.Error{
			Code:   CodeDeploymentCANotFound,
			Detail: "the bloc's vault can't list " + exodusRoot + "/, so the deployment CA can't be found",
		}
	}

	leaves, err := exodusLeaves(exodus)
	if err != nil {
		return "", err
	}

	var (
		matches []string
		caPEM   string
	)

	for _, leafPath := range leaves {
		leaf, err := exodus.GetAll(leafPath)
		if errors.Is(err, vault.ErrSecretNotFound) {
			continue
		}

		if err != nil {
			return "", fmt.Errorf("reading the exodus data at %s: %w", leafPath, err)
		}

		raw, _ := leaf[exodusKeyURL].(string)
		if got, ok := originOf(raw); !ok || got != want {
			continue
		}

		ca, _ := leaf[ExodusKeyDeploymentCA].(string)
		if strings.TrimSpace(ca) == "" {
			continue
		}

		if !holdsCertificate(ca) {
			return "", &firstrun.Error{
				Code:   firstrunready.CodeCAInvalid,
				Detail: fmt.Sprintf("the exodus key %s at %s holds no certificate", ExodusKeyDeploymentCA, leafPath),
			}
		}

		matches = append(matches, leafPath)
		caPEM = ca
	}

	switch len(matches) {
	case 0:
		return "", &firstrun.Error{
			Code: CodeDeploymentCANotFound,
			Detail: fmt.Sprintf("no exodus data under %s/ names the managing system's address beside %s; "+
				"deploy the managing system first, or name its CA with --ca", exodusRoot, ExodusKeyDeploymentCA),
		}
	case 1:
		return caPEM, nil
	default:
		return "", &firstrun.Error{
			Code: CodeDeploymentCAAmbiguous,
			Detail: fmt.Sprintf("the exodus data at %s all name the managing system's address beside %s; "+
				"name its CA with --ca", strings.Join(matches, ", "), ExodusKeyDeploymentCA),
		}
	}
}

// exodusLeaves lists every exodusRoot/<env>/<kit> leaf, in order.
func exodusLeaves(store exodusVault) ([]string, error) {
	envs, err := store.List(exodusRoot)
	if errors.Is(err, vault.ErrSecretNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("listing %s/: %w", exodusRoot, err)
	}

	var leaves []string

	for _, env := range envs {
		env = strings.TrimSuffix(env, "/")
		if !plainSegment(env) {
			continue
		}

		envPath := exodusRoot + "/" + env

		kits, err := store.List(envPath)
		if errors.Is(err, vault.ErrSecretNotFound) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("listing %s/: %w", envPath, err)
		}

		for _, kit := range kits {
			if strings.HasSuffix(kit, "/") || !plainSegment(kit) {
				continue
			}

			leaves = append(leaves, envPath+"/"+kit)
		}
	}

	sort.Strings(leaves)

	return leaves, nil
}

// plainSegment reports whether s is one non-empty vault path segment.
func plainSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\") &&
		strings.IndexFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f }) < 0
}

// originOf gives raw's https origin with its host in lower case and the
// default port dropped, or false when raw isn't an https address with a
// host.
func originOf(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return "", false
	}

	parsed, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Hostname() == "" || parsed.User != nil {
		return "", false
	}

	host := strings.ToLower(parsed.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}

	if port := parsed.Port(); port != "" && port != "443" {
		host += ":" + port
	}

	return "https://" + host, true
}

// holdsCertificate reports whether text holds at least one PEM
// certificate that parses.
func holdsCertificate(text string) bool {
	rest := []byte(text)

	for {
		var block *pem.Block

		block, rest = pem.Decode(rest)
		if block == nil {
			return false
		}

		if block.Type != "CERTIFICATE" {
			continue
		}

		_, err := x509.ParseCertificate(block.Bytes)
		if err == nil {
			return true
		}
	}
}

// termsAccepter signs the acceptance of terms with the key of the
// first-run code and sends it to the managing system at address, which
// roots verify.
type termsAccepter func(ctx context.Context, address string, roots *x509.CertPool, code, terms string) error

// errTermsHandled ends a wait that only accepts the terms, once it has.
var errTermsHandled = errors.New("the terms were accepted")

// maxTermsAnswer bounds the operator's answer to the terms question.
const maxTermsAnswer = 64

// acmeTerms is the bloc build's terms step for a bloc whose certificate
// comes from an ACME directory.
type acmeTerms struct {
	h     firstRunHandoff
	store vault.FirstRunVault
	code  string
	// consent is the config's acme.accept_terms.
	consent bool
	// address is the managing system's origin, deploymentCA the PEM of
	// the CA that signs its certificate until the public one arrives,
	// and roots the system roots with that CA.
	address      string
	deploymentCA string
	roots        *x509.CertPool
	// problem is why the terms can't be accepted here, or nil.
	problem error
	// asked is set once the managing system asked for the terms, and
	// accepted once it took an acceptance.
	asked, accepted bool
}

// unfinished reports whether a wait that ended with err left terms the
// managing system asked for, or may still ask for, unaccepted.
func (t *acmeTerms) unfinished(err error) bool {
	if t == nil || t.accepted || err == nil {
		return false
	}

	return t.asked || firstrun.CodeOf(err) == firstrunready.CodeWaitTimedOut
}

// acmeTerms reads the bloc's acme leaf and returns the terms step, or nil
// when the bloc's certificate doesn't come from an ACME directory.
func (h firstRunHandoff) acmeTerms(store vault.FirstRunVault, state vault.FirstRunState) *acmeTerms {
	acme, err := vault.ReadACMEState(store, h.bloc)
	if err != nil {
		h.log.Warnw("Could not read the bloc's acme leaf, so the bloc build accepts no ACME terms", "bloc", h.bloc, "error", err)

		return nil
	}

	if acme.Source != vault.ACMESourceACME {
		return nil
	}

	t := &acmeTerms{h: h, store: store, code: state.Code, consent: acme.Consent}

	address, ok := originOf(state.URL)
	if !ok {
		t.problem = &firstrun.Error{
			Code:   firstrunready.CodeAddressInvalid,
			Detail: "the bloc records no https address for its managing system",
		}

		return t
	}

	t.address = address

	t.deploymentCA, err = DeploymentCA(store, address)
	if err != nil {
		t.problem = err

		return t
	}

	t.roots, err = firstrunready.Roots(t.deploymentCA)
	if err != nil {
		t.problem = err
	}

	return t
}

// hook is the wait's Terms callback. It accepts the terms on the config's
// consent, or asks the operator first, and records the acceptance in the
// acme leaf. With stop, it ends the wait once it has accepted.
func (t *acmeTerms) hook(stop bool) func(ctx context.Context, terms string) error {
	return func(ctx context.Context, terms string) error {
		t.asked = true

		if t.problem != nil {
			return t.problem
		}

		how := "on the bloc config's acme.accept_terms"

		if !t.consent {
			if !t.ask(terms) {
				return &firstrun.Error{Code: CodeTermsDeclined, Detail: "the ACME directory's terms weren't accepted"}
			}

			how = "on your answer"
		}

		accept := t.h.accept
		if accept == nil {
			accept = acceptTermsWithCode
		}

		err := accept(ctx, t.address, t.roots, t.code, terms)
		if err != nil {
			return fmt.Errorf("accepting the ACME directory's terms: %w", err)
		}

		t.accepted = true
		t.record(terms, how)

		if stop {
			return errTermsHandled
		}

		return nil
	}
}

// ask shows the terms link and reads the operator's answer.
func (t *acmeTerms) ask(terms string) bool {
	_, _ = fmt.Fprintf(t.h.w, "\nThe managing system orders its certificate from an ACME directory whose terms of service are at\n\n  %s\n\n"+
		"Do you accept these terms for the managing system's certificate account? [y/N] ", terms)

	if t.h.in == nil {
		return false
	}

	line, _ := bufio.NewReader(io.LimitReader(t.h.in, maxTermsAnswer)).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))

	return answer == "y" || answer == "yes"
}

// record writes the acceptance into the acme leaf. The managing system
// keeps its own record of the signed acceptance.
func (t *acmeTerms) record(terms, how string) {
	operator, now := t.h.operator, t.h.now
	if operator == nil {
		operator = buildOperator
	}

	if now == nil {
		now = time.Now
	}

	by, at := operator(), now()
	leaf := vault.ACMEConfigPath(t.h.bloc)

	err := vault.RecordACMETerms(t.store, t.h.bloc, vault.ACMETermsRecord{Terms: terms, By: by, At: at})
	if err != nil {
		t.h.log.Warnw("The managing system took the ACME terms, but the acme leaf doesn't record it", "bloc", t.h.bloc, "error", err)

		_, _ = fmt.Fprintf(t.h.w, "\nThe managing system accepted the ACME directory's terms at %s %s, but %s doesn't record it.\n",
			terms, how, leaf)

		return
	}

	t.h.log.Infow("Accepted the ACME directory's terms", "bloc", t.h.bloc, "terms", terms, "by", by)

	_, _ = fmt.Fprintf(t.h.w, "\nAccepted the ACME directory's terms at %s %s, as %s at %s, and recorded it in %s.\n",
		terms, how, by, at.UTC().Format(time.RFC3339), leaf)
}

// acceptOnly waits until the managing system asks for the terms and
// accepts them, and opens nothing. It reports false when the operator
// declined, which leaves the code unshown.
func (t *acmeTerms) acceptOnly(ctx context.Context) bool {
	if t.problem != nil {
		t.pointAtCommand(refusalDetail(t.problem), !t.h.terminal)

		return true
	}

	opts := t.h.options
	opts.Waiting = t.h.waiting()
	opts.Terms = t.hook(true)

	var err error

	opts.Roots, err = firstrunready.Roots(t.h.blocCA())
	if err == nil {
		opts.StatusRoots, err = firstrunready.Roots(t.h.blocCA())
	}

	if err != nil {
		t.pointAtCommand(refusalDetail(err), !t.h.terminal)

		return true
	}

	if !opts.StatusRoots.AppendCertsFromPEM([]byte(t.deploymentCA)) {
		t.pointAtCommand("the deployment CA holds no certificate", !t.h.terminal)

		return true
	}

	wait := t.h.wait
	if wait == nil {
		wait = firstrunready.Wait
	}

	_, _ = fmt.Fprintln(t.h.w, "\nWaiting for the managing system to ask for its ACME directory's terms.")

	err = wait(ctx, firstrunready.Target{Origin: t.address, Link: ""}, opts)

	switch {
	case err == nil || errors.Is(err, errTermsHandled):
		return true
	case firstrun.CodeOf(err) == CodeTermsDeclined:
		t.pointAtCommand("the terms weren't accepted at the prompt", true)

		return false
	default:
		t.h.log.Warnw("The bloc build didn't accept the ACME directory's terms", "bloc", t.h.bloc, "refusal", firstrun.CodeOf(err))
		t.pointAtCommand(refusalDetail(err), !t.h.terminal)

		return true
	}
}

// pointAtCommand says why the terms weren't accepted and prints the one
// command that accepts them, and with unshown, says the code waits.
func (t *acmeTerms) pointAtCommand(why string, unshown bool) {
	waits := ""
	if unshown {
		waits = " The first-run code stays unshown in the bloc's vault."
	}

	_, _ = fmt.Fprintf(t.h.w, "\nThe managing system can't order its public certificate until someone accepts its ACME "+
		"directory's terms, and the bloc build didn't, because %s.%s Run this at a terminal to read the terms and "+
		"accept them:\n\n  ocfp first-run accept-terms --bloc %s\n", why, waits, t.h.bloc)
}

// acceptTermsWithCode signs the acceptance with the key of code and sends
// it. The code's bytes and the key are wiped before it returns.
func acceptTermsWithCode(ctx context.Context, address string, roots *x509.CertPool, code, terms string) error {
	client, err := firstrunready.NewTermsClient(address, roots)
	if err != nil {
		return err //nolint:wrapcheck // a coded refusal
	}

	defer client.Close()

	buf := []byte(code)
	defer firstrun.Wipe(buf)

	_, priv, err := firstrun.KeyPairBytes(buf)
	if err != nil {
		return err //nolint:wrapcheck // a coded refusal that holds no code
	}

	defer firstrun.Wipe(priv)

	return client.Accept(ctx, priv, terms) //nolint:wrapcheck // a coded refusal
}

// buildOperator names who runs the build, as user@host.
func buildOperator() string {
	name := "unknown"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}

	host, err := os.Hostname()
	if err != nil || host == "" {
		return name
	}

	return name + "@" + host
}
