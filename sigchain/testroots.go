//go:build ocfp_testroots

package sigchain

// rootText holds the public key of RFC 8032 section 7.1 test vector 1,
// whose secret key the RFC publishes. The golden chain in testdata/chain
// uses it as its root, so a chain signed with the published seed
// verifies against a build with this tag. Only a build with the
// ocfp_testroots tag compiles this file, and CheckRelease refuses such a
// build when it carries a release version.
const rootText = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINdamAGCsQq31Uv+08lkBzoO4XLz2qYjJa8CGmj3B1Ea rfc8032-test-vector-1\n"

// testRoots is true, because this build trusts the public test root.
const testRoots = true
