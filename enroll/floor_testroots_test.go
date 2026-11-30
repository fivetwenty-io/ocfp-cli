//go:build ocfp_testroots

package enroll

import "testing"

// TestTestRootFloorAcceptsADevVersion shows that a build with the test
// root tag lowers the floor to 0.0.0-0 and installs a dev pseudo-version.
func TestTestRootFloorAcceptsADevVersion(t *testing.T) {
	t.Parallel()

	if MinimumWorkerVersion != "0.0.0-0" {
		t.Fatalf("the test root floor is %s, not 0.0.0-0", MinimumWorkerVersion)
	}

	set := buildSet(t, devManifest(), 1, setNotBefore, setNotAfter)

	v, err := VerifyManifestSet(testRoots(t), TrustState{}, set, setNow)
	if err != nil {
		t.Fatal(err)
	}

	if v.Manifest.Version != devVersion {
		t.Fatalf("the verified version is %s", v.Manifest.Version)
	}
}
