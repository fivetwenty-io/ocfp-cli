// Package blocenv renders the Genesis environment files of a bloc's mgmt
// vault and OCF BOSH director from the bloc config and the bloc's vault.
// It marks and guards each file the way package mgmtenv does, and its
// refusals are mgmtenv.Refusal values under the codes below.
package blocenv

// The codes that the mgmt vault verb and the OCF director verb refuse
// with. Each one is part of the verb's contract with whoever reads its
// output, so none of them ever changes once it ships.
const (
	// CodeVaultConfigMissing is a key the mgmt vault env file needs that
	// the bloc config or vault lacks, or holds in a form it cannot use.
	CodeVaultConfigMissing = "VAULT_CONFIG_MISSING"

	// CodeVaultEnvHandEdited is a mgmt vault env file that was not
	// generated, or was changed after it was.
	CodeVaultEnvHandEdited = "VAULT_ENV_HAND_EDITED"

	// CodeVaultEnvBusy is a mgmt vault env that another run or another
	// genesis process is acting on.
	CodeVaultEnvBusy = "VAULT_ENV_BUSY"

	// CodeVaultMgmtDown is a mgmt director that does not answer, so the
	// vault cannot be deployed through it.
	CodeVaultMgmtDown = "VAULT_MGMT_DIRECTOR_DOWN"

	// CodeVaultDeployFailed is a genesis deploy of the mgmt vault that
	// failed. Its output is withheld, so the code and the exit code are
	// the reason the job gives.
	CodeVaultDeployFailed = "VAULT_DEPLOY_FAILED"

	// CodeVaultStemcellUploadFailed is a mgmt director that did not take the
	// stemcell that the mgmt vault's env pins, so the deploy would refuse
	// for the missing stemcell.
	CodeVaultStemcellUploadFailed = "VAULT_STEMCELL_UPLOAD_FAILED"

	// CodeVaultInitFailed is a mgmt vault that the kit's init did not
	// initialize.
	CodeVaultInitFailed = "VAULT_INIT_FAILED"

	// CodeVaultSharesMissing is an initialized mgmt vault whose unseal
	// shares are not where the kit backs them up in the bloc's vault.
	CodeVaultSharesMissing = "VAULT_SHARES_MISSING"

	// CodeVaultUnsealFailed is a mgmt vault with a node that the kit's
	// unseal left sealed.
	CodeVaultUnsealFailed = "VAULT_UNSEAL_FAILED"

	// CodeVaultGateFailed is a mgmt vault that did not pass the final
	// checks.
	CodeVaultGateFailed = "VAULT_GATE_FAILED"

	// CodeVaultStateUnknown is a mgmt vault that the mgmt director lists and
	// that no node reports initialized, while some node can't be read. A
	// deploy could go over a vault that holds the bloc's secrets, so create
	// goes on only when its own record says that it is still building it. It
	// is also a vault that the director does not list and says that the login
	// may not read.
	CodeVaultStateUnknown = "VAULT_STATE_UNKNOWN"

	// CodeVaultMarkerUnreadable is any verb that opens the bloc's vault, or
	// that chooses a step by the bloc's vault-migrated marker, on a host
	// where that marker cannot be read. The verb cannot tell whether the
	// inception vault or the mgmt vault holds the bloc's secrets, and takes
	// neither for granted.
	CodeVaultMarkerUnreadable = "VAULT_MARKER_UNREADABLE"

	// CodeOCFConfigMissing is a key the OCF director env file needs that
	// the bloc config or vault lacks, or holds in a form it cannot use.
	CodeOCFConfigMissing = "OCF_CONFIG_MISSING"

	// CodeOCFEnvHandEdited is an OCF director env file that was not
	// generated, or was changed after it was.
	CodeOCFEnvHandEdited = "OCF_ENV_HAND_EDITED"

	// CodeOCFEnvBusy is an OCF director env that another run or another
	// genesis process is acting on.
	CodeOCFEnvBusy = "OCF_ENV_BUSY"

	// CodeOCFMgmtDown is a mgmt director that does not answer, so the OCF
	// director cannot be deployed through it.
	CodeOCFMgmtDown = "OCF_MGMT_DIRECTOR_DOWN"

	// CodeOCFDirectorExists is an OCF director that create already built
	// and checked, or that an update is partway through, and that answers.
	CodeOCFDirectorExists = "OCF_DIRECTOR_EXISTS"

	// CodeOCFDirectorMissing is an OCF director that the mgmt director does
	// not list, so there is nothing for an update to deploy again.
	CodeOCFDirectorMissing = "OCF_DIRECTOR_MISSING"

	// CodeOCFStateMissing is an OCF director that the mgmt director lists,
	// on a host that holds no record of building it, so create could deploy
	// over one that works. An update gives it too, while the vault-migrated
	// marker is absent as well, since it could read the bloc's secrets from
	// the wrong vault. It is also a director that the mgmt director does not
	// list and says that the login may not read.
	CodeOCFStateMissing = "OCF_STATE_MISSING"

	// CodeOCFGateFailed is an OCF director that did not pass the final
	// checks.
	CodeOCFGateFailed = "OCF_GATE_FAILED"

	// CodeOCFDeployFailed is a genesis deploy of the OCF director that
	// exited nonzero. The deploy's own output in the job's log says why.
	CodeOCFDeployFailed = "OCF_DEPLOY_FAILED"

	// CodeOCFStemcellUploadFailed is a mgmt director that did not take the
	// pinned stemcell for the OCF director's CPI. The genesis command that
	// exited nonzero is named, and its output in the job's log says why.
	CodeOCFStemcellUploadFailed = "OCF_STEMCELL_UPLOAD_FAILED"
)
