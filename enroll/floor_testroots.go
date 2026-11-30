//go:build ocfp_testroots

package enroll

// MinimumWorkerVersion is the embedded floor: no manifest below it
// installs, however it is signed. A build with the ocfp_testroots tag
// trusts the public test root and refuses to start at a release
// version, so it is only ever a dev or lab build. Its floor is 0.0.0-0,
// the lowest version there is, because a dev build of a module with no
// release tag records a 0.0.0 pseudo-version, which sorts below 0.0.0.
const MinimumWorkerVersion = "0.0.0-0"
