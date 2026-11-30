//go:build ocfp_testroots

package sigchain

import (
	"bytes"
	"testing"
)

// TestTaggedBuildTrustsTheTestRoot checks that a build with the
// ocfp_testroots tag trusts exactly the golden chain's root, RFC 8032
// test key 1, and that the golden chain verifies against Embedded.
func TestTaggedBuildTrustsTheTestRoot(t *testing.T) {
	t.Parallel()

	if !TestRoots() {
		t.Fatal("TestRoots is false with the ocfp_testroots tag")
	}

	tr, err := Embedded()
	if err != nil {
		t.Fatalf("Embedded = %v", err)
	}

	if len(tr.Roots) != 1 || !bytes.Equal(tr.Roots[0].Marshal(), sshPub(t, rfcKey(t, 0)).Marshal()) {
		t.Fatalf("Embedded holds %d roots, not just RFC 8032 test key 1", len(tr.Roots))
	}

	golden, err := ParseRoots(string(readTestdata(t, "chain/root.pub")))
	if err != nil || len(golden) != 1 || !bytes.Equal(golden[0].Marshal(), tr.Roots[0].Marshal()) {
		t.Fatalf("the embedded test root is not the golden chain's root: %v", err)
	}

	_, set := goldenSet(t)
	if _, err := Verify(WorkerManifest, tr, set, goldenNow); err != nil {
		t.Errorf("the golden chain against the embedded test root = %v", err)
	}

	if err := CheckRelease(TestRoots(), "v0.6.0"); CodeOf(err) != CodeTestRootsInRelease {
		t.Errorf("CheckRelease with the tag and a release version = %v", err)
	}
}
