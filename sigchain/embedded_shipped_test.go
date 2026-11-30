//go:build !ocfp_testroots

package sigchain

import (
	"bytes"
	"testing"
)

// TestShippedBuildHoldsNoTestRoot checks that a build without the
// ocfp_testroots tag trusts none of the RFC 8032 test keys, so the
// untagged binary's Embedded can't reach the test root.
func TestShippedBuildHoldsNoTestRoot(t *testing.T) {
	t.Parallel()

	if TestRoots() {
		t.Fatal("TestRoots is true without the ocfp_testroots tag")
	}

	tr, err := Embedded()
	if err != nil {
		t.Fatalf("Embedded = %v", err)
	}

	for n := range rfcSeeds {
		test := sshPub(t, rfcKey(t, n)).Marshal()

		for _, root := range tr.Roots {
			if bytes.Equal(root.Marshal(), test) {
				t.Errorf("the shipped roots hold RFC 8032 test key %d", n+1)
			}
		}
	}

	if err := CheckBuild(); err != nil {
		t.Errorf("CheckBuild = %v without the tag", err)
	}
}
