package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

var (
	// ErrHolderKey says a holder's key file does not hold exactly one
	// OpenPGP public key that can encrypt.
	ErrHolderKey = errors.New("the holder's file does not hold one OpenPGP public key that can encrypt")

	// ErrHolderPrivateKey says a holder's key file holds private key
	// material, which no share holder hands over.
	ErrHolderPrivateKey = errors.New("the holder's file holds a private key, and only a public key may be given")
)

// Holder is a share holder's OpenPGP public key. Only the holder's
// private key, which never reaches ocfp, opens a share sealed to it.
type Holder struct {
	// Name is the key's primary user ID, and Fingerprint its primary
	// key's fingerprint in upper-case hex.
	Name, Fingerprint string

	entity *openpgp.Entity
}

// ReadHolder reads a holder's ASCII-armored OpenPGP public key. It refuses
// private key material, more or fewer than one key, and a key with no
// usable encryption key.
func ReadHolder(armored []byte) (Holder, error) {
	if n := bytes.Count(armored, []byte("-----BEGIN PGP ")); n != 1 {
		return Holder{}, fmt.Errorf("%w: it holds %d armored blocks", ErrHolderKey, n)
	}

	if bytes.Contains(armored, []byte("-----BEGIN PGP PRIVATE KEY BLOCK-----")) {
		return Holder{}, ErrHolderPrivateKey
	}

	list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(armored))
	if err != nil {
		return Holder{}, fmt.Errorf("%w: %s", ErrHolderKey, err.Error())
	}

	if len(list) != 1 {
		return Holder{}, fmt.Errorf("%w: it holds %d keys", ErrHolderKey, len(list))
	}

	e := list[0]
	if e.PrivateKey != nil {
		return Holder{}, ErrHolderPrivateKey
	}

	for _, s := range e.Subkeys {
		if s.PrivateKey != nil {
			return Holder{}, ErrHolderPrivateKey
		}
	}

	_, ok := e.EncryptionKey(time.Now())
	if !ok {
		return Holder{}, fmt.Errorf("%w: it has no valid encryption key", ErrHolderKey)
	}

	return Holder{Name: primaryName(e), Fingerprint: hexFingerprint(e.PrimaryKey.Fingerprint), entity: e}, nil
}

// Seal encrypts share to the holder alone and returns the base64 of the
// binary OpenPGP message, the form OpenBao's pgp_keys init returns, so the
// holder opens it with base64 -d piped to gpg -d. It never returns or
// keeps the share.
func (h Holder) Seal(share []byte) (string, error) {
	if h.entity == nil {
		return "", ErrHolderKey
	}

	var buf bytes.Buffer

	w, err := openpgp.Encrypt(&buf, []*openpgp.Entity{h.entity}, nil, &openpgp.FileHints{IsBinary: true}, &packet.Config{})
	if err != nil {
		return "", fmt.Errorf("seal the share to %s: %w", h.Fingerprint, err)
	}

	_, err = w.Write(share)
	if err != nil {
		return "", fmt.Errorf("seal the share to %s: %w", h.Fingerprint, err)
	}

	err = w.Close()
	if err != nil {
		return "", fmt.Errorf("seal the share to %s: %w", h.Fingerprint, err)
	}

	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// primaryName is the key's primary user ID, or the first by name when it
// marks none.
func primaryName(e *openpgp.Entity) string {
	id := e.PrimaryIdentity()
	if id != nil {
		return id.Name
	}

	names := make([]string, 0, len(e.Identities))
	for n := range e.Identities {
		names = append(names, n)
	}

	sort.Strings(names)

	if len(names) == 0 {
		return ""
	}

	return names[0]
}

// hexFingerprint is a fingerprint in upper-case hex.
func hexFingerprint(fp []byte) string { return strings.ToUpper(hex.EncodeToString(fp)) }
