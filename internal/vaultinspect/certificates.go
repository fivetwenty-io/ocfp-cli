package vaultinspect

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// The bounds of a certificate report. A report that reaches one says that
// it is truncated.
const (
	maxCertificates = 1000
	maxLocations    = 32
	maxNamesListed  = 50
	maxUnread       = 100
	maxText         = 256
	maxValue        = 1 << 20
	maxDepth        = 32
)

// Report is every certificate that a bloc's own vault paths hold, soonest
// expiry first. Unread names the places that could not be read, so a
// reader never takes the report for the whole, and Truncated says that it
// reached a bound.
type Report struct {
	ReadAt       string        `json:"readAt"`
	Certificates []Certificate `json:"certificates"`
	Unread       []Unread      `json:"unread"`
	Truncated    bool          `json:"truncated"`
}

// Certificate is the public facts of one certificate, and every place that
// holds it. SignedBy is the fingerprint of the CA in the same report whose
// key signed it. It is empty for a certificate that signed itself, and for
// one whose CA the report doesn't hold.
type Certificate struct {
	Fingerprint string     `json:"fingerprint"`
	Subject     string     `json:"subject"`
	Issuer      string     `json:"issuer"`
	Serial      string     `json:"serial"`
	NotBefore   string     `json:"notBefore"`
	NotAfter    string     `json:"notAfter"`
	CA          bool       `json:"ca"`
	SelfSigned  bool       `json:"selfSigned"`
	SignedBy    string     `json:"signedBy"`
	Key         string     `json:"key"`
	Names       []string   `json:"names"`
	Locations   []Location `json:"locations"`

	expires time.Time
	parsed  *x509.Certificate
}

// Location is one key of one path that holds a certificate. Chain says
// that the certificate follows another in the value, as an issuer in a
// chain or a further root in a bundle does.
//
// Env and Kit are the Genesis deployment that the path belongs to. Both are
// empty for a path of no deployment, and for one that the exodus of the
// bloc's environments doesn't settle.
type Location struct {
	Path  string `json:"path"`
	Key   string `json:"key"`
	Env   string `json:"env"`
	Kit   string `json:"kit"`
	Chain bool   `json:"chain"`
}

// Unread is a place that could not be read, with why. Key is empty for a
// path that could not be read at all.
type Unread struct {
	Path string `json:"path"`
	Key  string `json:"key"`
	Code Code   `json:"code"`
}

// CodeCertificateMalformed is a value that holds a certificate block which
// does not parse.
const CodeCertificateMalformed Code = "CERTIFICATE_MALFORMED"

// errStop ends a walk that has reached a bound of a report.
var errStop = errors.New("the report has reached a bound")

// scan gathers a report.
type scan struct {
	r      Reader
	report Report
	byID   map[string]*Certificate
	seen   map[string]bool
}

// Certificates reads the certificates that bloc's own paths hold, as of
// now. A path the token may not read, and a certificate that does not
// parse, is named in the report, and any other failure ends the read. When
// ctx reaches its deadline, the report holds what was read by then and says
// that it is truncated.
func Certificates(ctx context.Context, r Reader, bloc string, now time.Time) (Report, error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return Report{}, fmt.Errorf("read the vault: %w", ctx.Err())
	}

	r = within{ctx: ctx, r: r}

	all, err := roots(r, bloc)
	if err != nil {
		return Report{}, err
	}

	s := &scan{
		r:      r,
		report: Report{ReadAt: now.UTC().Format(time.RFC3339), Unread: []Unread{}},
		byID:   map[string]*Certificate{},
		seen:   map[string]bool{},
	}

	for _, root := range all {
		err = s.walk(ctx, root, 0)
		if errors.Is(err, errStop) {
			break
		}

		if err != nil {
			return Report{}, err
		}
	}

	s.sign()
	s.place(bloc)

	s.report.Certificates = make([]Certificate, 0, len(s.byID))
	for _, c := range s.byID {
		s.report.Certificates = append(s.report.Certificates, *c)
	}

	slices.SortFunc(s.report.Certificates, func(a, b Certificate) int {
		if n := a.expires.Compare(b.expires); n != 0 {
			return n
		}

		return strings.Compare(a.Fingerprint, b.Fingerprint)
	})

	return s.report, nil
}

// sign names the CA of each certificate. Of several certificates of the CA
// key that signed one, it takes the one that ends last.
func (s *scan) sign() {
	cas := map[string][]*Certificate{}

	for _, c := range s.byID {
		if c.CA {
			cas[string(c.parsed.RawSubject)] = append(cas[string(c.parsed.RawSubject)], c)
		}
	}

	for _, c := range s.byID {
		if c.SelfSigned {
			continue
		}

		var signer *Certificate

		for _, ca := range cas[string(c.parsed.RawIssuer)] {
			if ca == c || c.parsed.CheckSignatureFrom(ca.parsed) != nil {
				continue
			}

			if signer == nil || laterCA(ca, signer) {
				signer = ca
			}
		}

		if signer != nil {
			c.SignedBy = signer.Fingerprint
		}
	}
}

// laterCA reports whether a ends after b. Two that end together go by their
// fingerprints, so that a report is the same each time.
func laterCA(a, b *Certificate) bool {
	if n := a.expires.Compare(b.expires); n != 0 {
		return n > 0
	}

	return a.Fingerprint > b.Fingerprint
}

// deployment is one Genesis deployment, and the paths it keeps.
type deployment struct{ env, kit, exodus, secrets string }

// place names the deployment of each location. The walk has seen the exodus
// of every deployment by now, and what it saw is all that this goes by.
func (s *scan) place(bloc string) {
	var known []deployment

	for path := range s.seen {
		env, kit, ok := strings.Cut(strings.TrimPrefix(path, exodusPrefix+"/"), "/")
		if ok && strings.HasPrefix(path, exodusPrefix+"/") && ownEnv(bloc, env) && !strings.Contains(kit, "/") {
			known = append(known, deployment{env, kit, path, "secret/" + strings.ReplaceAll(env, "-", "/") + "/" + kit})
		}
	}

	for _, c := range s.byID {
		for i := range c.Locations {
			c.Locations[i].Env, c.Locations[i].Kit = owner(known, c.Locations[i].Path)
		}
	}
}

// owner returns the deployment that path belongs to, or nothing when there
// is none or more than one.
func owner(known []deployment, path string) (env, kit string) {
	under := func(root string) bool { return path == root || strings.HasPrefix(path, root+"/") }

	for _, d := range known {
		if !under(d.exodus) && !under(d.secrets) {
			continue
		}

		if env != "" {
			return "", ""
		}

		env, kit = d.env, d.kit
	}

	return env, kit
}

// walk reads the secret at path and then every path under it.
func (s *scan) walk(ctx context.Context, path string, depth int) error {
	if s.seen[path] {
		return nil
	}

	s.seen[path] = true

	if err := s.ended(ctx); err != nil {
		return err
	}

	if depth > maxDepth {
		s.report.Truncated = true

		return nil
	}

	data, err := s.r.GetAll(path)
	if ended := s.ended(ctx); err != nil && ended != nil {
		return ended
	}

	switch {
	case errors.Is(err, vault.ErrSecretNotFound):
	case err != nil:
		if err := s.unread(path, err); err != nil {
			return err
		}
	default:
		if err := s.secret(path, data); err != nil {
			return err
		}
	}

	names, err := s.r.List(path)
	if ended := s.ended(ctx); err != nil && ended != nil {
		return ended
	}

	if err != nil {
		return s.unread(path, err)
	}

	for _, n := range slices.Sorted(slices.Values(names)) {
		child := path + "/" + strings.TrimSuffix(n, "/")
		if unsealKeys(child) {
			continue
		}

		if !plainPath(child) {
			s.report.Truncated = true

			continue
		}

		if err := s.walk(ctx, child, depth+1); err != nil {
			return err
		}
	}

	return nil
}

// ended returns what ends the walk once ctx has. A deadline cuts the report
// short, and says so in it.
func (s *scan) ended(ctx context.Context) error {
	switch err := ctx.Err(); {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		s.report.Truncated = true

		return errStop
	default:
		return fmt.Errorf("read the vault: %w", err)
	}
}

// unread records a path the token may not read, and returns any other
// failure, which every later read would meet too.
func (s *scan) unread(path string, err error) error {
	e := readError(path, err)
	if e.Code != CodeDenied {
		return e
	}

	s.addUnread(Unread{Path: path, Code: e.Code})

	return nil
}

func (s *scan) addUnread(u Unread) {
	switch {
	case slices.Contains(s.report.Unread, u):
	case len(s.report.Unread) == maxUnread:
		s.report.Truncated = true
	default:
		s.report.Unread = append(s.report.Unread, u)
	}
}

// secret records every certificate among the values of the secret at path.
func (s *scan) secret(path string, data map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(data)) {
		v, ok := data[key].(string)
		if !ok || !strings.Contains(v, "-----BEGIN CERTIFICATE-----") {
			continue
		}

		if len(v) > maxValue {
			s.report.Truncated = true

			continue
		}

		if err := s.value(path, key, []byte(v)); err != nil {
			return err
		}
	}

	return nil
}

// value records each certificate block of one value. It passes over every
// other block, a private key among them.
func (s *scan) value(path, key string, rest []byte) error {
	found := 0

	for {
		var block *pem.Block

		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}

		if block.Type != "CERTIFICATE" {
			continue
		}

		found++

		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			s.addUnread(Unread{Path: path, Key: key, Code: CodeCertificateMalformed})

			continue
		}

		if err := s.certificate(cert, Location{Path: path, Key: key, Chain: found > 1}); err != nil {
			return err
		}
	}

	if found == 0 {
		s.addUnread(Unread{Path: path, Key: key, Code: CodeCertificateMalformed})
	}

	return nil
}

// certificate records cert at loc.
func (s *scan) certificate(cert *x509.Certificate, loc Location) error {
	sum := sha256.Sum256(cert.Raw)
	id := hex.EncodeToString(sum[:])

	c, ok := s.byID[id]
	if !ok {
		if len(s.byID) == maxCertificates {
			s.report.Truncated = true

			return errStop
		}

		facts := s.facts(cert, id)
		c = &facts
		s.byID[id] = c
	}

	switch {
	case slices.Contains(c.Locations, loc):
	case len(c.Locations) == maxLocations:
		s.report.Truncated = true
	default:
		c.Locations = append(c.Locations, loc)
	}

	return nil
}

// facts states the public facts of cert.
func (s *scan) facts(cert *x509.Certificate, id string) Certificate {
	names := slices.Clone(cert.DNSNames)
	for _, ip := range cert.IPAddresses {
		names = append(names, ip.String())
	}

	if len(names) > maxNamesListed {
		names = names[:maxNamesListed]
		s.report.Truncated = true
	}

	for i := range names {
		names[i] = text(names[i])
	}

	if names == nil {
		names = []string{}
	}

	return Certificate{
		Fingerprint: id,
		Subject:     text(cert.Subject.String()),
		Issuer:      text(cert.Issuer.String()),
		Serial:      cert.SerialNumber.Text(16),
		NotBefore:   cert.NotBefore.UTC().Format(time.RFC3339),
		NotAfter:    cert.NotAfter.UTC().Format(time.RFC3339),
		CA:          cert.IsCA,
		SelfSigned:  string(cert.RawSubject) == string(cert.RawIssuer) && cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature) == nil,
		Key:         keyKind(cert),
		Names:       names,
		Locations:   []Location{},
		expires:     cert.NotAfter,
		parsed:      cert,
	}
}

// keyKind names the algorithm and size of cert's public key.
func keyKind(cert *x509.Certificate) string {
	switch k := cert.PublicKey.(type) {
	case *rsa.PublicKey:
		return fmt.Sprintf("RSA %d", k.N.BitLen())
	case *ecdsa.PublicKey:
		return "ECDSA " + k.Curve.Params().Name
	case ed25519.PublicKey:
		return "Ed25519"
	}

	return cert.PublicKeyAlgorithm.String()
}

// text returns s with no character that doesn't print, and at most
// maxText runes of it.
func text(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}

		return r
	}, s)

	if r := []rune(s); len(r) > maxText {
		s = string(r[:maxText])
	}

	return s
}
