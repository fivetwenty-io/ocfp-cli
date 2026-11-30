//go:build !ocfp_testroots

package enroll

// MinimumWorkerVersion is the embedded floor: no manifest below it
// installs, however it is signed.
const MinimumWorkerVersion = "0.0.0"
