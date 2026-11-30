//go:build !ocfp_testroots

package enroll

import "testing"

// TestShippedFloorRefusesADevVersion shows that a build without the
// test root tag keeps the 0.0.0 floor and refuses a dev pseudo-version.
func TestShippedFloorRefusesADevVersion(t *testing.T) {
	t.Parallel()

	if MinimumWorkerVersion != "0.0.0" {
		t.Fatalf("the shipped floor is %s, not 0.0.0", MinimumWorkerVersion)
	}

	set := buildSet(t, devManifest(), 1, setNotBefore, setNotAfter)

	_, err := VerifyManifestSet(testRoots(t), TrustState{}, set, setNow)
	if CodeOf(err) != CodeVersionBelowFloor {
		t.Fatalf("err = %v, want %s", err, CodeVersionBelowFloor)
	}
}
