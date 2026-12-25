package vault

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// CheckSealedShare takes a share that Seal made. It refuses everything
// else, and above all a plain share, however it is dressed up.
func TestCheckSealedShareTakesOnlyAnEncryptedShare(t *testing.T) {
	t.Parallel()

	const plain = "planted-plain-share-51c2"

	h, err := ReadHolder(armored(t, false))
	must(t, err)

	sealed, err := h.Seal([]byte(plain))
	must(t, err)

	err = CheckSealedShare(sealed)
	if err != nil {
		t.Fatalf("a sealed share is refused: %v", err)
	}

	raw, err := base64.StdEncoding.DecodeString(sealed)
	must(t, err)

	encode := func(parts ...[]byte) string { return base64.StdEncoding.EncodeToString(bytes.Join(parts, nil)) }

	var literal, passphrase bytes.Buffer

	w, err := packet.SerializeLiteral(nopCloser{&literal}, true, "", 0)
	must(t, err)
	_, err = w.Write([]byte(plain))
	must(t, err)
	must(t, w.Close())

	w, err = openpgp.SymmetricallyEncrypt(&passphrase, []byte("a passphrase"), nil, nil)
	must(t, err)
	_, err = w.Write([]byte(plain))
	must(t, err)
	must(t, w.Close())

	for name, s := range map[string]string{
		"nothing":                       "",
		"a plain share":                 plain,
		"a plain share in base64":       encode([]byte(plain)),
		"a hex share":                   strings.Repeat("0a1b", 16) + "ff",
		"a literal packet":              encode(literal.Bytes()),
		"a message for a passphrase":    encode(passphrase.Bytes()),
		"a sealed share and a tail":     encode(raw, []byte(plain)),
		"a sealed share and a literal":  encode(raw, literal.Bytes()),
		"a literal and a sealed share":  encode(literal.Bytes(), raw),
		"two sealed shares":             encode(raw, raw),
		"a sealed share cut short":      encode(raw[:40]),
		"a sealed share and a new line": sealed + "\n",
		"a sealed share that is huge":   strings.Repeat("A", sealedShareMax+4),
	} {
		err := CheckSealedShare(s)
		if !errors.Is(err, ErrNotSealedShare) {
			t.Errorf("%s: %v, want ErrNotSealedShare", name, err)
			continue
		}

		if err.Error() != ErrNotSealedShare.Error() {
			t.Errorf("%s: the refusal says more than the rule: %v", name, err)
		}
	}
}

// nopCloser is a writer that ends without closing what is under it.
type nopCloser struct{ *bytes.Buffer }

func (nopCloser) Close() error { return nil }
