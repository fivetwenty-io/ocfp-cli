package vault

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

//nolint:gochecknoglobals // one keypair for the package's tests, made once
var testHolderEntity = sync.OnceValues(func() (*openpgp.Entity, error) {
	return openpgp.NewEntity("Test Holder", "", "holder@example.invalid", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
})

func testHolderKeys(t *testing.T) *openpgp.Entity {
	t.Helper()

	e, err := testHolderEntity()
	must(t, err)

	return e
}

func armored(t *testing.T, private bool) []byte {
	t.Helper()

	var buf bytes.Buffer

	kind := openpgp.PublicKeyType
	if private {
		kind = openpgp.PrivateKeyType
	}

	w, err := armor.Encode(&buf, kind, nil)
	must(t, err)

	if private {
		must(t, testHolderKeys(t).SerializePrivateWithoutSigning(w, nil))
	} else {
		must(t, testHolderKeys(t).Serialize(w))
	}

	must(t, w.Close())

	return buf.Bytes()
}

func TestReadHolderReadsAPublicKey(t *testing.T) {
	t.Parallel()

	h, err := ReadHolder(armored(t, false))
	must(t, err)

	want := strings.ToUpper(strings.TrimSpace(hexFingerprint(testHolderKeys(t).PrimaryKey.Fingerprint)))
	if h.Fingerprint != want || h.Name != "Test Holder <holder@example.invalid>" {
		t.Errorf("ReadHolder = %q %q, want %q", h.Name, h.Fingerprint, want)
	}
}

func TestReadHolderRefusesAPrivateKeyAndJunk(t *testing.T) {
	t.Parallel()

	_, err := ReadHolder(armored(t, true))
	if !errors.Is(err, ErrHolderPrivateKey) {
		t.Errorf("a private key: %v", err)
	}

	_, err = ReadHolder([]byte("not a key"))
	if !errors.Is(err, ErrHolderKey) {
		t.Errorf("junk: %v", err)
	}

	two := append(armored(t, false), armored(t, false)...)

	_, err = ReadHolder(two)
	if !errors.Is(err, ErrHolderKey) {
		t.Errorf("two keys: %v", err)
	}
}

func TestHolderSealEncryptsOnlyForTheHolder(t *testing.T) {
	t.Parallel()

	h, err := ReadHolder(armored(t, false))
	must(t, err)

	share := []byte("share-plain-value")

	sealed, err := h.Seal(share)
	must(t, err)

	if strings.Contains(sealed, "share-plain-value") {
		t.Fatal("the sealed share holds the plain share")
	}

	raw, err := base64.StdEncoding.DecodeString(sealed)
	must(t, err)

	md, err := openpgp.ReadMessage(bytes.NewReader(raw), openpgp.EntityList{testHolderKeys(t)}, nil, nil)
	must(t, err)

	got, err := io.ReadAll(md.UnverifiedBody)
	must(t, err)

	if !bytes.Equal(got, share) {
		t.Error("the holder's key does not open the sealed share")
	}

	again, err := h.Seal(share)
	must(t, err)

	if again == sealed {
		t.Error("two seals of one share are the same")
	}
}
