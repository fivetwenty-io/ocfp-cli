package vault

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"

	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// ErrNotSealedShare says that a text isn't one unseal share sealed to a
// holder. It never says what the text is, because it could be a plain
// share.
var ErrNotSealedShare = errors.New("it isn't a share that is encrypted to a holder's key")

// sealedShareMax bounds the bytes of a sealed share. One is about a
// kilobyte for the largest key in use.
const sealedShareMax = 16 << 10

// CheckSealedShare reports whether s is what Holder.Seal returns: the
// base64 of one OpenPGP message that is encrypted to a public key, with
// nothing before it or after it. It opens nothing, so it can't say whose
// key opens the message.
func CheckSealedShare(s string) error {
	if len(s) > sealedShareMax {
		return ErrNotSealedShare
	}

	raw, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || base64.StdEncoding.EncodeToString(raw) != s {
		return ErrNotSealedShare
	}

	r := bytes.NewReader(raw)

	for keys := 0; ; keys++ {
		p, err := packet.Read(r)
		if err != nil {
			return ErrNotSealedShare
		}

		switch p := p.(type) {
		case *packet.EncryptedKey:
			continue
		case *packet.SymmetricallyEncrypted:
			_, err := io.Copy(io.Discard, p.Contents)
			if err != nil || keys == 0 || !p.IntegrityProtected || r.Len() != 0 {
				return ErrNotSealedShare
			}

			return nil
		default:
			return ErrNotSealedShare
		}
	}
}
