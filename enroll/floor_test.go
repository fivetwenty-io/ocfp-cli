package enroll

import "testing"

// devVersion is the manifest version of a dev build of a module with no
// release tag: its 0.0.0 pseudo-version, without the leading v.
const devVersion = "0.0.0-20261129204708-50da71992554"

// devManifest is the golden manifest at the dev version.
func devManifest() Manifest {
	m := goldenManifest()
	m.Version, m.MinimumVersion = devVersion, devVersion

	return m
}

func TestTheTestRootFloorIsTheLowestVersion(t *testing.T) {
	t.Parallel()

	const lowest = "0.0.0-0"

	if !ValidVersion(lowest) || !ValidVersion(MinimumWorkerVersion) {
		t.Fatalf("a floor is not a valid version")
	}

	for _, v := range []string{"0.0.0-0", "0.0.0-1", "0.0.0-0.0", "0.0.0-a", devVersion, "0.0.0", "0.0.1", "1.4.0"} {
		if CompareVersions(lowest, v) > 0 {
			t.Errorf("%s sorts below %s", v, lowest)
		}
	}

	if CompareVersions(devVersion, "0.0.0") >= 0 {
		t.Errorf("the dev version %s does not sort below 0.0.0", devVersion)
	}
}
