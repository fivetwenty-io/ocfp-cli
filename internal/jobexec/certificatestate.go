package jobexec

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// heldCertificate is a certificate as the vault holds it, whose key is its
// own. key is a digest of the key as it is stored, which is compared in
// memory and never shown.
type heldCertificate struct {
	cert *x509.Certificate
	key  [sha256.Size]byte
}

var (
	errCertificateUnread  = errors.New("the vault didn't give it")
	errCertificateInvalid = errors.New("it holds no certificate with the key that belongs to it")
)

// readCertificate reads the certificate and key at path. It fails with
// vault.ErrSecretNotFound when nothing is there, or when what was there is
// deleted. No error of it carries anything that the vault said or holds.
func readCertificate(secrets secretReader, path string) (heldCertificate, error) {
	data, err := secrets.GetAll(path)

	switch {
	case errors.Is(err, vault.ErrSecretNotFound):
		return heldCertificate{}, vault.ErrSecretNotFound
	case err != nil:
		return heldCertificate{}, errCertificateUnread
	case vault.DeletedVersion(data):
		return heldCertificate{}, vault.ErrSecretNotFound
	}

	cert, _ := data["certificate"].(string)
	key, _ := data["key"].(string)

	pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil {
		return heldCertificate{}, errCertificateInvalid
	}

	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return heldCertificate{}, errCertificateInvalid
	}

	return heldCertificate{cert: leaf, key: sha256.Sum256([]byte(key))}, nil
}

// certificateSet is the certificates of one run, and what the vault held
// for them and for their CAs before genesis ran.
type certificateSet struct {
	// base is where the deployment keeps its secrets, paths are the
	// certificates under it, and signers gives the CA of each.
	base    string
	paths   []string
	signers map[string]string

	verb    certificateVerb
	secrets secretReader
	now     func() time.Time

	leaves, cas map[string]heldCertificate
}

// before reads what the vault holds, and refuses the whole run when any one
// certificate or CA isn't fit for it.
func (s *certificateSet) before() error {
	s.leaves, s.cas = map[string]heldCertificate{}, map[string]heldCertificate{}

	for _, path := range s.caPaths() {
		ca, err := readCertificate(s.secrets, s.base+path)
		if err != nil {
			return certFail(codeCertsCA, "the CA %s can't sign: %s", path, heldReason(err))
		}

		switch now := s.now(); {
		case !ca.cert.IsCA || !ca.cert.BasicConstraintsValid:
			return certFail(codeCertsCA, "the certificate at %s isn't a CA, so it can't sign", path)
		case now.After(ca.cert.NotAfter):
			return certFail(codeCertsCA, "the CA %s expired on %s, so nothing it signs would be trusted", path, certificateDay(ca))
		case now.Before(ca.cert.NotBefore):
			return certFail(codeCertsCA, "the CA %s isn't valid yet", path)
		}

		s.cas[path] = ca
	}

	for _, path := range s.paths {
		err := s.leafBefore(path)
		if err != nil {
			return err
		}
	}

	return nil
}

// leafBefore checks one certificate before genesis runs. A certificate that
// its CA didn't sign was put there by somebody, and a renewal would put one
// that the CA signs in its place.
func (s *certificateSet) leafBefore(path string) error {
	held, err := readCertificate(s.secrets, s.base+path)
	missing := errors.Is(err, vault.ErrSecretNotFound)

	switch {
	case s.verb.issue && missing:
		return nil
	case s.verb.issue && errors.Is(err, errCertificateUnread):
		return certFail(codeCertsRefused, "%s can't be issued, because the vault didn't say whether anything is there", path)
	case s.verb.issue:
		return certFail(codeCertsRefused, "%s can't be issued, because the vault already holds something there", path)
	case err != nil:
		return certFail(codeCertsRefused, "%s can't be renewed: %s", path, heldReason(err))
	case held.cert.IsCA:
		return certFail(codeCertsRefused, "the certificate at %s is a CA, and this job never changes one", path)
	case held.cert.CheckSignatureFrom(s.cas[s.signers[path]].cert) != nil:
		return certFail(codeCertsRefused, "%s wasn't signed by %s, and a renewal would replace it with one that is", path, s.signers[path])
	}

	s.leaves[path] = held

	return nil
}

// preview logs what genesis is about to do.
func (s *certificateSet) preview(j Job) error {
	for _, path := range s.paths {
		ca := s.signers[path]

		err := j.Log("stdout", path+" is signed by "+ca+", which expires "+certificateDay(s.cas[ca])+
			". The CA's serial number and revocation list will change, and its certificate and key won't.")
		if err != nil {
			return err
		}
	}

	return nil
}

// after reads everything back, whatever genesis exited with, and logs what
// became of each certificate. It fails when a CA changed, and when any
// certificate isn't what the run was for.
func (s *certificateSet) after(j Job, exit int) error {
	short, moved := 0, 0

	for _, path := range s.paths {
		line, ok := s.leafAfter(path)

		stream := "stdout"

		if ok {
			moved++
		} else {
			short++
			stream = "stderr"
		}

		err := j.Log(stream, line)
		if err != nil {
			return err
		}
	}

	if moved > 0 {
		err := j.Log("stdout", s.inService())
		if err != nil {
			return err
		}
	}

	for _, path := range s.caPaths() {
		ca, err := readCertificate(s.secrets, s.base+path)
		if err != nil || ca.key != s.cas[path].key || !ca.cert.Equal(s.cas[path].cert) {
			return certFail(codeCertsCAChanged, "the certificate or key of the CA %s changed, or can't be read back, so look at it before the next deploy", path)
		}
	}

	switch {
	case short > 0:
		return certFail(codeCertsUnfinished, "%d of %d certificates were not %s, and genesis exited %d", short, len(s.paths), s.verb.done, exit)
	case exit != 0:
		return certFail(codeCertsUnfinished, "every certificate was %s, but genesis exited %d", s.verb.done, exit)
	}

	return nil
}

// leafAfter says what became of the certificate at path, and whether it is
// what the run was for.
func (s *certificateSet) leafAfter(path string) (string, bool) {
	ca := s.signers[path]
	was, renewal := s.leaves[path]
	fell := path + " was not " + s.verb.done

	now, err := readCertificate(s.secrets, s.base+path)

	switch {
	case errors.Is(err, vault.ErrSecretNotFound) && !renewal:
		return fell, false
	case err != nil:
		return path + " can't be read back: " + heldReason(err), false
	case renewal && now.cert.Equal(was.cert) && now.key == was.key:
		return fell, false
	case renewal && now.key != was.key:
		return path + " was replaced, and its key changed", false
	case now.cert.IsCA || now.cert.CheckSignatureFrom(s.cas[ca].cert) != nil:
		return path + " was replaced, and it isn't signed by " + ca, false
	case renewal && !now.cert.NotAfter.After(was.cert.NotAfter):
		return path + " was replaced, and it doesn't expire any later", false
	}

	line := path + " is " + s.verb.done + ", and it expires " + certificateDay(now)
	if now.cert.NotAfter.After(s.cas[ca].cert.NotAfter) {
		line += ". The CA " + ca + " expires before " + path + " does, on " + certificateDay(s.cas[ca])
	}

	return line + ".", true
}

// inService says what is still to do once certificates have changed.
func (s *certificateSet) inService() string {
	if s.verb.issue {
		return "An issued certificate isn't in service until the deployment is deployed again."
	}

	return "A renewed certificate isn't in service until the deployment is deployed again, and the old certificate stays valid until it expires."
}

// caPaths are the CAs of the run, each once and in order.
func (s *certificateSet) caPaths() []string {
	return slices.Compact(slices.Sorted(maps.Values(s.signers)))
}

// certificateDay is the day a certificate expires.
func certificateDay(c heldCertificate) string { return c.cert.NotAfter.UTC().Format(time.DateOnly) }

// heldReason says why a certificate couldn't be used.
func heldReason(err error) string {
	if errors.Is(err, vault.ErrSecretNotFound) {
		return "nothing is there"
	}

	return strings.TrimSpace(err.Error())
}
