package vaultinspect

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// The codes of the sealed shares alone.
const (
	// CodeSharesNone is a vault with no record of a handoff, because its
	// bloc hasn't been through the migration that writes it.
	CodeSharesNone Code = "VAULT_SHARES_NONE"
	// CodeSharesInvalid is a record that isn't the one the migration
	// writes. Something in it could be a plain share, so none of it leaves.
	CodeSharesInvalid Code = "VAULT_SHARES_INVALID"
	// CodeConfigUnread is a bloc whose config can't be read, so the kit
	// that keeps the record isn't known.
	CodeConfigUnread Code = "BLOC_CONFIG_UNREADABLE"
)

// sharesMax is the most shares a vault splits its key into.
const sharesMax = 255

// holderFingerprint is an OpenPGP fingerprint as the handoff records it.
var holderFingerprint = regexp.MustCompile(`\A([0-9A-F]{40}|[0-9A-F]{64})\z`)

// SharesReport is the unseal shares of a bloc's management vault, each
// encrypted to the OpenPGP public key of the person who holds it. Env and
// Kit are the Genesis environment and the kit that deploy the vault, and
// Threshold of the shares open it.
type SharesReport struct {
	ReadAt      string        `json:"readAt"`
	Bloc        string        `json:"bloc"`
	Env         string        `json:"env"`
	Kit         string        `json:"kit"`
	Threshold   int           `json:"threshold"`
	HandedOffAt string        `json:"handedOffAt"`
	Shares      []SealedShare `json:"shares"`
}

// SealedShare is one share. Holder is the name on the holder's key, and
// Share is the base64 of a binary OpenPGP message that only the private key
// of Fingerprint opens.
type SealedShare struct {
	Number      int    `json:"number"`
	Holder      string `json:"holder"`
	Fingerprint string `json:"fingerprint"`
	Share       string `json:"share"`
}

// Shares reads the encrypted unseal shares that the migration handed off in
// the bloc's management vault, whose kit is the one kit gives. It reads
// that one record and never the plain keys beside it. Each share is checked
// to be encrypted, and when anything in the record is out of place it gives
// nothing of it.
func Shares(ctx context.Context, r Reader, bloc string, now time.Time, kit func(bloc string) (string, error)) (SharesReport, error) {
	name, err := kit(bloc)
	if err != nil {
		return SharesReport{}, &Error{Code: CodeConfigUnread}
	}

	env := planes(bloc)[0]
	path := "secret/" + strings.ReplaceAll(env, "-", "/") + "/" + name + "/vault/seal/handoff"

	if !plainPath(path) {
		return SharesReport{}, &Error{Code: CodePathInvalid}
	}

	d, err := within{ctx: ctx, r: r}.GetAll(path)

	switch {
	case errors.Is(err, vault.ErrSecretNotFound):
		return SharesReport{}, &Error{Code: CodeSharesNone, Path: path}
	case err != nil:
		return SharesReport{}, readError(path, err)
	case vault.DeletedVersion(d):
		return SharesReport{}, &Error{Code: CodeSharesNone, Path: path}
	}

	report := SharesReport{ReadAt: now.UTC().Format(time.RFC3339), Bloc: bloc, Env: env, Kit: name}
	if !report.fill(d) {
		return SharesReport{}, &Error{Code: CodeSharesInvalid, Path: path}
	}

	return report, nil
}

// fill takes the shares from the handoff's record d, and reports whether
// the record is whole and in its form.
func (s *SharesReport) fill(d map[string]any) bool {
	value := func(key string) string {
		v, _ := d[key].(string)

		return v
	}

	count, err := strconv.Atoi(value("shares"))
	if err != nil || count < 1 || count > sharesMax {
		return false
	}

	s.Threshold, err = strconv.Atoi(value("threshold"))
	if err != nil || s.Threshold < 1 || s.Threshold > count {
		return false
	}

	at, err := time.Parse(time.RFC3339, value("handed_off_at"))
	if err != nil {
		return false
	}

	s.HandedOffAt = at.UTC().Format(time.RFC3339)

	if _, more := d["share"+strconv.Itoa(count+1)]; more {
		return false
	}

	for i := 1; i <= count; i++ {
		n := strconv.Itoa(i)
		share := SealedShare{Number: i, Holder: text(value("holder" + n)), Fingerprint: value("fingerprint" + n), Share: value("share" + n)}

		if !holderFingerprint.MatchString(share.Fingerprint) || vault.CheckSealedShare(share.Share) != nil {
			return false
		}

		s.Shares = append(s.Shares, share)
	}

	return true
}
