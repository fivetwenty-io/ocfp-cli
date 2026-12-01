package firstrun

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	root "github.com/fivetwenty-io/ocfp-cli/firstrun"
)

// termsTestCode is the published first code, which the vector below signs
// with.
const termsTestCode = "AAAQ-EAYE-AUDA-OCAJ-BIFQ-YDIO"

// The vector below pins one statement and its signature, made with the
// published first code over a fixed challenge, terms link, address, and
// server key. The managing system pins the same bytes, so a drift in
// either side shows up here first. The challenge opens with its own
// label, ocfp-setup-claim-v1, and holds a nonce of the bytes 0 to 31 and
// an issue time of 0x6afeba90, which makes it 59 bytes.
const (
	termsVectorAudience  = "https://core.example"
	termsVectorChallenge = "6f6366702d73657475702d636c61696d2d7631" +
		"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f" +
		"000000006afeba90"
	termsVectorTerms     = "https://acme.example/terms-v2.pdf"
	termsVectorStatement = "136f6366702d73657475702d7465726d732d7632005e6f6366702d73657475702d636c61696d2d7631" +
		"000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f" +
		"000000006afeba90002168747470733a2f2f61636d652e6578616d706c652f7465726d732d76322e706466" +
		"001468747470733a2f2f636f72652e6578616d706c65" +
		"5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a"
	termsVectorSignature = "cf45f8f58714048c22a6bbb20e9ef2d9abfd2fc8dd9cc994e51f1c98042e7f83" +
		"7af69f7ef5b1e05178de2c45ac5a053f05d0f15ecdafcfef8ddb3359fde28908"
)

func mustHex(t *testing.T, text string) []byte {
	t.Helper()

	b, err := hex.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

func TestTermsStatementMatchesThePinnedVector(t *testing.T) {
	t.Parallel()

	got, err := termsStatement(mustHex(t, termsVectorChallenge), termsVectorTerms, termsBinding{
		Audience:  termsVectorAudience,
		ServerKey: bytes.Repeat([]byte{0x5a}, serverKeySize),
	})
	if err != nil {
		t.Fatal(err)
	}

	if hex.EncodeToString(got) != termsVectorStatement {
		t.Fatalf("the statement is %x, want %s", got, termsVectorStatement)
	}

	_, priv, err := root.KeyPair(termsTestCode)
	if err != nil {
		t.Fatal(err)
	}

	defer root.Wipe(priv)

	if sig := hex.EncodeToString(ed25519.Sign(priv, got)); sig != termsVectorSignature {
		t.Fatalf("the signature is %s, want %s", sig, termsVectorSignature)
	}

	if termsStatementLabel != "ocfp-setup-terms-v2" || len(termsStatementLabel) != 19 {
		t.Fatalf("the label is %q", termsStatementLabel)
	}
}

func TestTermsStatementRefusesWhatTheCoreWouldNotTake(t *testing.T) {
	t.Parallel()

	challenge := mustHex(t, termsVectorChallenge)
	good := termsBinding{Audience: "https://core.example", ServerKey: bytes.Repeat([]byte{1}, serverKeySize)}

	cases := map[string]struct {
		challenge []byte
		terms     string
		bind      termsBinding
		want      error
	}{
		"no challenge":          {nil, termsVectorTerms, good, errTermsChallenge},
		"an overlong challenge": {make([]byte, maxChallenge+1), termsVectorTerms, good, errTermsChallenge},
		"no terms":              {challenge, "", good, errTermsURL},
		"overlong terms":        {challenge, "https://acme.example/" + strings.Repeat("a", maxTermsURL), good, errTermsURL},
		"terms with a space":    {challenge, "https://acme.example/a b", good, errTermsURL},
		"terms with a control":  {challenge, "https://acme.example/\n", good, errTermsURL},
		"terms over http":       {challenge, "http://acme.example/t.pdf", good, errTermsURL},
		"terms with a fragment": {challenge, "https://acme.example/t.pdf#x", good, errTermsURL},
		"terms with a user":     {challenge, "https://u:p@acme.example/t.pdf", good, errTermsURL},
		"terms with no host":    {challenge, "https:///t.pdf", good, errTermsURL},
		"no audience":           {challenge, termsVectorTerms, termsBinding{ServerKey: good.ServerKey}, errTermsBinding},
		"a spaced audience":     {challenge, termsVectorTerms, termsBinding{Audience: "https://a b", ServerKey: good.ServerKey}, errTermsBinding},
		"no server key":         {challenge, termsVectorTerms, termsBinding{Audience: good.Audience}, errTermsBinding},
		"a short server key":    {challenge, termsVectorTerms, termsBinding{Audience: good.Audience, ServerKey: good.ServerKey[1:]}, errTermsBinding},
	}

	for name, c := range cases {
		_, err := termsStatement(c.challenge, c.terms, c.bind)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

func TestNormalizeCoreURL(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"https://Core.Example":          "https://core.example",
		"https://core.example/":         "https://core.example",
		"https://core.example:443":      "https://core.example",
		"https://core.example:8443":     "https://core.example:8443",
		"HTTPS://core.example":          "https://core.example",
		"https://127.0.0.1:9000":        "https://127.0.0.1:9000",
		"https://[::1]":                 "https://[::1]",
		"https://[::1]:9000":            "https://[::1]:9000",
		"https://xn--bcher-kva.example": "https://xn--bcher-kva.example",
	} {
		got, err := normalizeCoreURL(raw)
		if err != nil || got != want {
			t.Errorf("%q: got %q, %v, want %q", raw, got, err, want)
		}
	}

	for _, raw := range []string{
		"",
		"core.example",
		"http://core.example",
		"https://",
		"https://user:secret@core.example",
		"https://core.example/path",
		"https://core.example?x=1",
		"https://core.example#frag",
		"https://core.example:",
		"https://core.example:0",
		"https://core.example:08443",
		"https://core.example:70000",
		"https://core.example.",
		"https://core..example",
		"https://bücher.example",
		"https://core.example.123",
		"https://core.example.0x1f",
		"https://010.1.1.1",
		"https://[::ffff:1.2.3.4]",
		"https://[FE80::1%25eth0]",
		"https://" + strings.Repeat("a", 64) + ".example",
	} {
		got, err := normalizeCoreURL(raw)
		if err == nil {
			t.Errorf("%q was taken as %q", raw, got)

			continue
		}

		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: the error repeats the password: %v", raw, err)
		}
	}
}

func TestSafeTermsTextShowsEveryControlByte(t *testing.T) {
	t.Parallel()

	got := safeTermsText("a\x1b[2Jb\xffc​d")
	if strings.ContainsAny(got, "\x1b\xff​") || !strings.Contains(got, `\x1b`) || !strings.Contains(got, `\xff`) {
		t.Errorf("got %q", got)
	}

	if long := safeTermsText(strings.Repeat("a", 1000)); len(long) > maxTermsDetail+3 {
		t.Errorf("the text isn't cut: %d bytes", len(long))
	}
}

func TestTermsStatementTakesTermsWithAQuery(t *testing.T) {
	t.Parallel()

	challenge := mustHex(t, termsVectorChallenge)
	good := termsBinding{Audience: "https://core.example", ServerKey: bytes.Repeat([]byte{1}, serverKeySize)}

	for _, terms := range []string{"https://acme.example/t.pdf?x=1", "https://acme.example/t.pdf?"} {
		if _, err := termsStatement(challenge, terms, good); err != nil {
			t.Errorf("%s: %v", terms, err)
		}
	}
}

// termsTestClosedName is the managing system's name, spelled from its code
// points so this file never holds it.
func termsTestClosedName() string {
	return string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})
}

func TestFirstRunFilesNeverNameTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := termsTestClosedName()

	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	if len(paths) < 4 {
		t.Fatalf("found only %v", paths)
	}

	for _, path := range paths {
		text, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}

		if strings.Contains(strings.ToLower(string(text)), name) {
			t.Errorf("%s holds the name", path)
		}
	}
}

func TestCheckCoreAddressRefusesWhatTheClientRefuses(t *testing.T) {
	t.Parallel()

	for _, address := range []string{"", "http://core.example", "https://core.example/x", "https://u@core.example"} {
		err := CheckCoreAddress(address)
		if root.CodeOf(err) != CodeAddressInvalid {
			t.Errorf("%q: %v, want %s", address, err, CodeAddressInvalid)
		}
	}

	if err := CheckCoreAddress("https://core.example"); err != nil {
		t.Errorf("a plain https address was refused: %v", err)
	}
}
