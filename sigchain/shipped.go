//go:build !ocfp_testroots

package sigchain

import _ "embed"

// rootText holds the shipped root keys, which the release signing
// ceremony writes to embedded/roots.pub.
//
//go:embed embedded/roots.pub
var rootText string

// testRoots is false, because this build trusts only the shipped roots.
const testRoots = false
