package enroll

import (
	"os"
	"strings"
	"testing"
)

// TestFallbackRootFilesNeverNameTheManagingSystem searches the files
// that carry the fallback root, and the address that names one, for
// the managing system's name. The package-wide search covers them too;
// this one fails on its own when one of these files changes, so the
// trust anchor's wire form and doc comments stay generic.
func TestFallbackRootFilesNeverNameTheManagingSystem(t *testing.T) {
	t.Parallel()

	name := closedName()

	for _, path := range []string{"address.go", "address_test.go", "pin.go", "pin_test.go", "anchor_name_test.go"} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(strings.ToLower(string(b)), name) {
			t.Errorf("%s holds the name", path)
		}
	}

	a := goldenAddress(t)
	a.CAPin = ""
	a.FallbackPin = fallbackPin

	s, err := a.Encode()
	if err != nil {
		t.Fatal(err)
	}

	_, enc, _ := strings.Cut(s, addressPath)
	if strings.Contains(strings.ToLower(s+decodePayload(t, enc)), name) {
		t.Error("an address with a fallback root holds the name")
	}
}
