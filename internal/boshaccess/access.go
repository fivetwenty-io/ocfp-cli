// Package boshaccess reads what a reader needs to reach each BOSH director
// of a bloc with that director's read-only UAA client: the director's
// address and CA, its UAA's address and CA, and the client's id and
// secret. Each comes from the exodus of the Genesis environment that
// deploys the director.
//
// The record carries a credential, so the package never logs, formats, or
// returns in an error any value it reads. It logs and names only director
// names and exodus key names, and a Director or an Access formats and logs
// as its names alone. Only encoding/json writes the values, for a caller
// that prints the record.
package boshaccess

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
)

// The exodus keys of a director environment that the access record reads.
// The bosh kit writes url and ca_cert for every director. The UAA keys and
// the client keys are those of the kit's read-only bloc worker client, a
// UAA client whose only authority is bosh.read.
const (
	KeyURL          = "url"
	KeyCACert       = "ca_cert"
	KeyUAAURL       = "uaa_url"
	KeyUAACACert    = "uaa_ca_cert"
	KeyClientID     = "bloc_worker_client_id"
	KeyClientSecret = "bloc_worker_client_secret" // #nosec G101 -- an exodus key name, not a hardcoded secret
)

// CodeAccessMissing is the refusal code of a read that found a director
// whose exodus lacks a key of the access record, or holds a value of it
// that cannot be used.
const CodeAccessMissing progress.Code = "DIRECTOR_ACCESS_MISSING"

// ErrMissing is matched by the error of a read refused with
// CodeAccessMissing.
var ErrMissing = errors.New("a director's access record is missing")

// ErrUnread is matched by the error of a read that could not read a
// director's exodus.
var ErrUnread = errors.New("a director's exodus could not be read")

// clientID is the form of a UAA client id the record accepts.
var clientID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// maxSecret is the most bytes of a client secret the record accepts.
const maxSecret = 1024

// Access is the access record of a bloc's directors, in name order.
// Directors is never null when Read succeeds, so a record of no directors
// writes as an empty list.
type Access struct {
	Directors []Director `json:"directors"`
}

// Director is how a reader reaches one director with its read-only client.
// Name is the Genesis environment that deploys it.
type Director struct {
	Name         string `json:"name"`
	URL          string `json:"url"`
	CACert       string `json:"caCert"`
	UAAURL       string `json:"uaaUrl"`
	UAACACert    string `json:"uaaCaCert"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

// Format writes the director's name alone, whatever the verb, so a
// director passed to a print or a log call shows no credential.
func (d Director) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "{director %s}", d.Name)
}

// MarshalLogObject logs the director's name alone.
func (d Director) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddString("name", d.Name)

	return nil
}

// Format writes the record's director names alone, whatever the verb.
func (a Access) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "{directors %s}", strings.Join(a.names(), " "))
}

// MarshalLogObject logs the record's director names alone.
func (a Access) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddString("directors", strings.Join(a.names(), " "))

	return nil
}

func (a Access) names() []string {
	out := make([]string, 0, len(a.Directors))
	for _, d := range a.Directors {
		out = append(out, d.Name)
	}

	return out
}

// DirectorKeys names a director and the exodus keys of its access record
// that it lacks or holds unusable values for.
type DirectorKeys struct {
	Name string
	Keys []string
}

// MissingError refuses a read that found directors without a usable access
// record. It names the directors and the keys, and never a value.
type MissingError struct {
	Directors []DirectorKeys
}

// Error returns the code followed by each director and the keys it lacks.
func (e *MissingError) Error() string {
	parts := make([]string, 0, len(e.Directors))
	for _, d := range e.Directors {
		parts = append(parts, fmt.Sprintf("the director %s has no usable %s in its exodus",
			d.Name, strings.Join(d.Keys, ", ")))
	}

	return string(CodeAccessMissing) + ": " + strings.Join(parts, "; ")
}

// Is matches ErrMissing.
func (e *MissingError) Is(target error) bool { return target == ErrMissing }

// As gives the refusal as a *progress.Refusal, so a caller can act on its
// code.
func (e *MissingError) As(target any) bool {
	r, ok := target.(**progress.Refusal)
	if !ok {
		return false
	}

	*r = &progress.Refusal{Code: CodeAccessMissing, Message: strings.TrimPrefix(e.Error(), string(CodeAccessMissing)+": ")}

	return true
}

// UnreadError is a read that could not read the exodus of the directors it
// names.
type UnreadError struct {
	Directors []string
}

// Error names the directors whose exodus could not be read.
func (e *UnreadError) Error() string {
	return "the exodus of the director " + strings.Join(e.Directors, ", ") + " could not be read"
}

// Is matches ErrUnread.
func (e *UnreadError) Is(target error) bool { return target == ErrUnread }

// Options are what Read reads from.
type Options struct {
	// DeploymentsDir is the directory of the host's deployment
	// repositories.
	DeploymentsDir string
	// Reader reads a director environment's exodus.
	Reader boshinventory.ExodusReader
	// Keep reports whether Read reads the environment env at all. An
	// environment it drops is never asked. Nil keeps every one.
	Keep func(env string) bool
	// Pending reports whether the director that env, in the repository at
	// dir, deploys is not there yet, as while it is first built. Read
	// leaves such a director out without asking it. It may be nil.
	Pending func(dir, env string) bool
	// Log receives what Read does, by director and key names only. Nil
	// logs nothing.
	Log *zap.SugaredLogger
}

// Read reads the access record of every director under o.DeploymentsDir
// that o.Keep keeps and o.Pending does not name. It answers every director
// or none: when any director's exodus cannot be read it returns an
// *UnreadError, and otherwise when any director lacks a usable key it
// returns a *MissingError, which carries CodeAccessMissing.
func Read(ctx context.Context, o Options) (Access, error) {
	log := o.Log
	if log == nil {
		log = zap.NewNop().Sugar()
	}

	envs, err := directorEnvs(o)
	if err != nil {
		return Access{}, err
	}

	out := Access{Directors: []Director{}}

	var (
		unread  []string
		missing []DirectorKeys
	)

	for _, e := range envs {
		if o.Pending != nil && o.Pending(e.Dir, e.Name) {
			log.Debugw("Left out a director that is not built yet", "director", e.Name)

			continue
		}

		raw, err := o.Reader.Exodus(ctx, e.Dir, e.Name)
		if err != nil {
			log.Debugw("Could not read a director's exodus", "director", e.Name)

			unread = append(unread, e.Name)

			continue
		}

		d, bad := fromExodus(e.Name, raw)
		if len(bad) > 0 {
			log.Debugw("A director's exodus lacks a usable access key", "director", e.Name, "keys", bad)

			missing = append(missing, DirectorKeys{Name: e.Name, Keys: bad})

			continue
		}

		log.Debugw("Read a director's access record", "director", e.Name)

		out.Directors = append(out.Directors, d)
	}

	if len(unread) > 0 {
		return Access{}, &UnreadError{Directors: unread}
	}

	if len(missing) > 0 {
		return Access{}, &MissingError{Directors: missing}
	}

	return out, nil
}

// directorEnvs lists the director environments o keeps.
func directorEnvs(o Options) ([]boshinventory.DirectorEnv, error) {
	envs, err := boshinventory.DirectorEnvs(o.DeploymentsDir, o.Keep)
	if err != nil {
		return nil, fmt.Errorf("list the directors: %w", err)
	}

	return envs, nil
}

// fromExodus builds the director name's access record from its exodus,
// and names in key order each key it lacks or holds an unusable value of.
func fromExodus(name string, raw map[string]any) (Director, []string) {
	return fromKeys(name, raw, KeyClientID, KeyClientSecret)
}

// fromKeys builds the record of name's director with the client whose id
// and secret the keys idKey and secretKey hold.
func fromKeys(name string, raw map[string]any, idKey, secretKey string) (Director, []string) {
	var bad []string

	field := func(key string, usable func(string) bool) string {
		s, ok := raw[key].(string)
		if !ok || !usable(s) {
			bad = append(bad, key)

			return ""
		}

		return s
	}

	d := Director{
		Name:         name,
		URL:          field(KeyURL, httpsURL),
		CACert:       field(KeyCACert, certificates),
		UAAURL:       field(KeyUAAURL, httpsURL),
		UAACACert:    field(KeyUAACACert, certificates),
		ClientID:     field(idKey, clientID.MatchString),
		ClientSecret: field(secretKey, secret),
	}

	return d, bad
}

// httpsURL reports whether s is an https URL of a host and an optional
// port, with no user, path, query, or fragment.
func httpsURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}

	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Opaque == "" &&
		(u.Path == "" || u.Path == "/") && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// certificates reports whether s is one or more PEM certificates and
// nothing else, so a private key never passes for a CA.
func certificates(s string) bool {
	rest := []byte(s)
	n := 0

	for {
		var b *pem.Block

		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}

		if b.Type != "CERTIFICATE" {
			return false
		}

		if _, err := x509.ParseCertificate(b.Bytes); err != nil {
			return false
		}

		n++
	}

	return n > 0 && strings.TrimSpace(string(rest)) == ""
}

// secret reports whether s can be a client secret: not empty, not too
// long, and free of spaces and control characters.
func secret(s string) bool {
	if s == "" || len(s) > maxSecret {
		return false
	}

	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}
