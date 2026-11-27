package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/sigchain"
	"golang.org/x/crypto/ssh"
)

// The environment variables that carry the release signing material. The
// key is the only secret. The statement, the revocation, and their
// signatures are public, and they travel base64-encoded so that their
// exact bytes survive the secret store.
const (
	envKey           = "OCFP_RELEASE_SIGNING_KEY"
	envStatement     = "OCFP_RELEASE_SIGNING_KEY_STATEMENT"
	envStatementSig  = "OCFP_RELEASE_SIGNING_KEY_STATEMENT_SIG"
	envRevocation    = "OCFP_SIGNING_KEY_REVOCATION"
	envRevocationSig = "OCFP_SIGNING_KEY_REVOCATION_SIG"
)

// The window rules for signing. A key whose window ends within
// refuseWithin signs nothing, and one whose window ends within warnWithin
// signs with a warning, so a new key is signed before the old one ends.
const (
	refuseWithin = 7 * 24 * time.Hour
	warnWithin   = 21 * 24 * time.Hour
)

// maxKeyText bounds the private key's text. An OpenSSH Ed25519 key is
// about 400 bytes.
const maxKeyText = 16 << 10

// errRefused marks a refusal the command reports with exit code 1.
var errRefused = errors.New("release-sign")

func refusef(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errRefused}, args...)...)
}

// material is the release signing key with its statement and the root's
// newest revocation statement.
type material struct {
	key        ed25519.PrivateKey
	statement  sigchain.Signed
	revocation sigchain.Signed
	parsed     sigchain.Statement
	warning    string
}

// loadMaterial reads the signing material from getenv and checks it at
// the clock reading now: the key is an unencrypted Ed25519 key, the
// statement is a release signing key statement for that same key, the
// revocation parses, and the statement's window has begun and ends more
// than refuseWithin from now. It never puts the key's bytes in an error.
func loadMaterial(getenv func(string) string, now time.Time) (material, error) {
	key, err := parseKey(getenv(envKey))
	if err != nil {
		return material{}, err
	}

	var m material

	m.key = key

	for _, part := range []struct {
		env string
		dst *[]byte
		max int
	}{
		{envStatement, &m.statement.Bytes, sigchain.MaxStatement},
		{envStatementSig, &m.statement.Signature, sigchain.MaxSignature},
		{envRevocation, &m.revocation.Bytes, sigchain.MaxRevocation},
		{envRevocationSig, &m.revocation.Signature, sigchain.MaxSignature},
	} {
		b, err := decodeEnv(getenv, part.env, part.max)
		if err != nil {
			return material{}, err
		}

		*part.dst = b
	}

	st, err := sigchain.ParseStatement(m.statement.Bytes, sigchain.CLIRelease.StatementDomain)
	if err != nil {
		return material{}, refusef("%s: %v", envStatement, err)
	}

	m.parsed = st

	pub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		return material{}, refusef("%s: the key has no public half: %v", envKey, err)
	}

	if sigchain.KeyLine(pub) != st.Key {
		return material{}, refusef("%s is not the key that %s names", envKey, envStatement)
	}

	if _, err := sigchain.ParseRevocation(m.revocation.Bytes); err != nil {
		return material{}, refusef("%s: %v", envRevocation, err)
	}

	warning, err := windowCheck(st, now)
	if err != nil {
		return material{}, err
	}

	m.warning = warning

	return m, nil
}

// windowCheck refuses a statement whose window has not begun or ends
// within refuseWithin of now, and returns a warning when it ends within
// warnWithin.
func windowCheck(st sigchain.Statement, now time.Time) (string, error) {
	end := st.NotAfter.Format(time.DateOnly)

	switch left := st.NotAfter.Sub(now); {
	case now.Before(st.NotBefore):
		return "", refusef("the release signing key with serial %d is not valid until %s", st.Serial, st.NotBefore.Format(time.RFC3339))
	case left < refuseWithin:
		return "", refusef("the release signing key with serial %d ends on %s, within %d days, so it signs nothing; "+
			"sign a new release signing key on the offline machine", st.Serial, end, int(refuseWithin.Hours()/24))
	case left < warnWithin:
		return fmt.Sprintf("the release signing key with serial %d ends on %s, in %d days; "+
			"sign the next release signing key and re-sign the supported releases before then",
			st.Serial, end, int(left.Hours()/24)), nil
	default:
		return "", nil
	}
}

func parseKey(text string) (ed25519.PrivateKey, error) {
	if text == "" {
		return nil, refusef("%s is not set", envKey)
	}

	if len(text) > maxKeyText {
		return nil, refusef("%s is longer than %d bytes", envKey, maxKeyText)
	}

	raw, err := ssh.ParseRawPrivateKey([]byte(text))

	var missing *ssh.PassphraseMissingError

	switch {
	case errors.As(err, &missing):
		return nil, refusef("%s is encrypted; store the release signing key without a passphrase in the environment secret", envKey)
	case err != nil:
		return nil, refusef("%s is not an OpenSSH private key", envKey)
	}

	switch k := raw.(type) {
	case *ed25519.PrivateKey:
		return *k, nil
	case ed25519.PrivateKey:
		return k, nil
	default:
		return nil, refusef("%s is not an Ed25519 key", envKey)
	}
}

// decodeEnv reads the base64 value of name, with any white space the
// secret store kept, and bounds the decoded bytes by limit.
func decodeEnv(getenv func(string) string, name string, limit int) ([]byte, error) {
	raw := strings.Join(strings.Fields(getenv(name)), "")
	if raw == "" {
		return nil, refusef("%s is not set", name)
	}

	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, refusef("%s is not base64: %v", name, err)
	}

	if len(b) == 0 || len(b) > limit {
		return nil, refusef("%s is empty or longer than %d bytes", name, limit)
	}

	return b, nil
}

// loadTrust reads the roots from path, or the roots and revocation built
// into this binary when path is empty.
func loadTrust(path string) (sigchain.Trust, error) {
	if path == "" {
		t, err := sigchain.Embedded()
		if err != nil {
			return sigchain.Trust{}, refusef("the built-in trust: %v", err)
		}

		return t, nil
	}

	b, err := os.ReadFile(path) // #nosec G304 G703 -- an operator-given roots file
	if err != nil {
		return sigchain.Trust{}, refusef("read the roots: %v", err)
	}

	roots, err := sigchain.ParseRoots(string(b))
	if err != nil {
		return sigchain.Trust{}, refusef("the roots: %v", err)
	}

	return sigchain.Trust{Roots: roots}, nil
}
