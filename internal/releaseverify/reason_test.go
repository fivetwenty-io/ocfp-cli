package releaseverify

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

func TestReasonCoversEveryCode(t *testing.T) {
	t.Parallel()

	codes := []string{
		CodeRootMissing, CodeVersionInvalid, CodeSetIncomplete, CodeSumsInvalid, CodeAssetMissing, CodeFetchFailed,
		sigchain.CodeSignatureInvalid, sigchain.CodeSigningKeyRevoked, sigchain.CodeSigningKeyWindowInvalid,
		sigchain.CodeSignatureExpired,
	}

	seen := map[string]string{}

	for _, code := range codes {
		err := fmt.Errorf("wrapped: %w", &sigchain.Error{Code: code, Detail: "detail"})

		r := Reason(err)
		if r == "" || strings.Contains(r, code) || strings.Contains(r, "detail") {
			t.Errorf("%s: reason %q is not an operator sentence of its own", code, r)
		}

		if other, dup := seen[r]; dup {
			t.Errorf("%s and %s share the reason %q", code, other, r)
		}

		seen[r] = code
	}
}

func TestReasonNamesTheEndAndTheClock(t *testing.T) {
	t.Parallel()

	c := newChain(t)
	now := testNotAfter.Add(72 * time.Hour)

	_, err := Verify(c.trust(t), testVersion, c.files(t, sumsFor(testVersion)), now)

	r := Reason(err)
	if !strings.Contains(r, "2027-01-31") || !strings.Contains(r, now.Format(time.RFC3339)) {
		t.Fatalf("reason %q does not name the end date and the clock", r)
	}

	early := testNotBefore.Add(-72 * time.Hour)
	_, err = Verify(c.trust(t), testVersion, c.files(t, sumsFor(testVersion)), early)

	if r := Reason(err); !strings.Contains(r, "not valid yet") || !strings.Contains(r, early.Format(time.RFC3339)) {
		t.Fatalf("reason %q does not say the signature is not valid yet", r)
	}
}

func TestReasonOfAnUncodedError(t *testing.T) {
	t.Parallel()

	if Reason(nil) != "" {
		t.Error("a nil error has a reason")
	}

	if Reason(errors.New("plain")) != "plain" {
		t.Error("an uncoded error lost its text")
	}

	if r := Reason(&sigchain.Error{Code: "OTHER", Detail: "d"}); r != "OTHER: d" {
		t.Errorf("an unknown code gave %q", r)
	}
}
