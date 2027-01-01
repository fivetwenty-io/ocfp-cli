// Package mgmtenv renders the Genesis environment file of a bloc's mgmt
// BOSH director from the bloc config and the bloc's vault, and guards that
// file against being overwritten once someone has edited it by hand.
package mgmtenv

import "fmt"

// The codes that the mgmt director verb refuses with. Each one is part of
// the verb's contract with whoever reads its output, so none of them ever
// changes once it ships.
const (
	// CodeConfigMissing is a required key that the bloc config or vault
	// lacks, or holds in a form the env file cannot use.
	CodeConfigMissing = "MGMT_CONFIG_MISSING"

	// CodeEnvHandEdited is an env file that was not generated, or was
	// changed after it was.
	CodeEnvHandEdited = "MGMT_ENV_HAND_EDITED"

	// CodeEnvBusy is an env that another genesis process is acting on, or
	// that a create-env, a delete-env, or a CPI is still at work on.
	CodeEnvBusy = "MGMT_ENV_BUSY"

	// CodeDirectorExists is a director that this verb already built and
	// that answers.
	CodeDirectorExists = "MGMT_DIRECTOR_EXISTS"

	// CodeStateLost is a director that answers while no create-env state
	// for it can be found.
	CodeStateLost = "MGMT_STATE_LOST"

	// CodeVMExists is a director that does not answer, and has no
	// create-env state, while Proxmox VE still has a VM of it.
	CodeVMExists = "MGMT_VM_EXISTS"

	// CodeVMUnknown is a Proxmox VE that did not say whether it still has
	// a VM of a director that does not answer.
	CodeVMUnknown = "MGMT_VM_UNKNOWN"

	// CodeStemcellDigest is a stemcell download whose SHA-1 is not the
	// pinned one.
	CodeStemcellDigest = "MGMT_STEMCELL_DIGEST"

	// CodeDeployFailed is a genesis deploy of the director that exited
	// nonzero. The deploy's own output in the job's log says why.
	CodeDeployFailed = "MGMT_DEPLOY_FAILED"

	// CodeGateFailed is a director that did not pass the final checks.
	CodeGateFailed = "MGMT_GATE_FAILED"

	// CodeEnvLoadFailed is an env that genesis could not load, or a list
	// of the director's that it could not read, for a reason genesis
	// gives. The refusal relays genesis's FATAL lines.
	CodeEnvLoadFailed = "ENV_LOAD_FAILED"

	// CodeKitFetchFailed is a kit that the env names and the deployment
	// repository does not hold, which genesis could not fetch.
	CodeKitFetchFailed = "KIT_FETCH_FAILED"
)

// Refusal is a reason the verb will not go on, under one of the codes
// above. Its reason names keys, paths, and files, and never a value read
// from the bloc config or vault.
type Refusal struct { //nolint:errname // a refusal is the verb's answer, not a fault, and callers match on this name
	Code   string
	Reason string
}

// Refuse returns the refusal with code and the reason format makes.
func Refuse(code, format string, args ...any) *Refusal {
	return &Refusal{Code: code, Reason: fmt.Sprintf(format, args...)}
}

// Error is the refusal as the verb reports it, the code first.
func (r *Refusal) Error() string {
	return r.Code + ": " + r.Reason
}
