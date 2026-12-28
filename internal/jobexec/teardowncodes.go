package jobexec

// The verbs that unwind a bloc from Stratos back to its mgmt director, in
// the order they run.
const (
	verbTeardownPlan              = "teardown.plan"
	verbTeardownStratos           = "teardown.stratos"
	verbTeardownOCFAddons         = "teardown.ocf-addons"
	verbTeardownBlacksmith        = "teardown.blacksmith"
	verbTeardownCF                = "teardown.cf"
	verbTeardownMgmtServices      = "teardown.mgmt-services"
	verbTeardownSweepDirectors    = "teardown.sweep-directors"
	verbTeardownOCFBosh           = "teardown.ocf-bosh"
	verbTeardownRescue            = "teardown.rescue"
	verbTeardownMgmtVault         = "teardown.mgmt-vault"
	verbTeardownSweepMgmtDirector = "teardown.sweep-mgmt-director"
	verbTeardownMgmtBosh          = "teardown.mgmt-bosh"
)

// verbTeardownStray deletes one deployment the plan names as a stray. It
// stands outside the unwind's order, since a stray blocks the verbs after
// the one whose turn it would be.
const verbTeardownStray = "teardown.stray"

// The codes the shared teardown steps refuse with, by step.
const (
	// The render step.
	codeTeardownConfigMissing = "TEARDOWN_CONFIG_MISSING"

	// The plan's inventory step.
	codeTeardownPlanFailed = "TEARDOWN_PLAN_FAILED"

	// The preflight step.
	codeTeardownBusy            = "TEARDOWN_BUSY"
	codeTeardownDirectorDown    = "TEARDOWN_DIRECTOR_DOWN"
	codeTeardownOrder           = "TEARDOWN_ORDER"
	codeTeardownPreflightFailed = "TEARDOWN_PREFLIGHT_FAILED"

	// The destroy steps.
	codeTeardownAppDeleteFailed      = "TEARDOWN_APP_DELETE_FAILED"
	codeTeardownServiceDeleteFailed  = "TEARDOWN_SERVICE_DELETE_FAILED"
	codeTeardownInstanceDeleteFailed = "TEARDOWN_INSTANCE_DELETE_FAILED"
	codeTeardownTerminateFailed      = "TEARDOWN_TERMINATE_FAILED"
	codeTeardownConfigLeft           = "TEARDOWN_CONFIG_LEFT"
	codeTeardownSweepFailed          = "TEARDOWN_SWEEP_FAILED"

	// The verify step.
	codeTeardownVerifyFailed = "TEARDOWN_VERIFY_FAILED"
)

// codeTeardownTerminateIncomplete is the code of the warning a terminate
// step gives when genesis exits nonzero after its director stops listing
// the deployment, so genesis stopped somewhere in its own cleanup. The step
// still succeeds once no config genesis names for the env is left.
const codeTeardownTerminateIncomplete = "TEARDOWN_TERMINATE_INCOMPLETE"

// The codes the verbs from the rescue on add, by step.
const (
	// The preflight step.
	codeTeardownRescueNotPersistent = "TEARDOWN_RESCUE_NOT_PERSISTENT"
	codeTeardownRescueMissing       = "TEARDOWN_RESCUE_MISSING"
	codeTeardownInceptionDown       = "TEARDOWN_INCEPTION_DOWN"

	// The steps of teardown.rescue.
	codeTeardownRescueFailed  = "TEARDOWN_RESCUE_FAILED"
	codeTeardownExportFailed  = "TEARDOWN_EXPORT_FAILED"
	codeTeardownRescueInvalid = "TEARDOWN_RESCUE_INVALID"

	// The preflight of each verb that removes a director, or the vault
	// before it, while that director lists a deployment the bloc keeps.
	codeTeardownKeptDeployment = "TEARDOWN_KEPT_DEPLOYMENT"

	// The reset-marker step of teardown.mgmt-vault, and the delete-env step
	// of teardown.mgmt-bosh.
	codeTeardownMarkerResetFailed = "TEARDOWN_MARKER_RESET_FAILED"
	codeTeardownDeleteEnvFailed   = "TEARDOWN_DELETE_ENV_FAILED"

	// The retire-vault-record step of teardown.sweep-mgmt-director, once
	// its move began, and the preflight of teardown.mgmt-bosh while that
	// move is not finished.
	codeTeardownRecordFailed     = "TEARDOWN_VAULT_RECORD_FAILED"
	codeTeardownRecordUnfinished = "TEARDOWN_VAULT_RECORD_UNFINISHED"
)

// codeTeardownRecordKept is the code of the warning that the old mgmt
// vault's shares and deployment record stay where they are in the inception
// vault, since the move could not start. The step still succeeds.
const codeTeardownRecordKept = "TEARDOWN_VAULT_RECORD_KEPT"

// The codes teardown.stray adds, by step.
const (
	// The render step, when the request names no deployment, a name that
	// is not a deployment's, or a director other than mgmt or ocf.
	codeTeardownStrayInvalid = "TEARDOWN_STRAY_INVALID"

	// The preflight step: the director does not list the deployment, an
	// unwind verb or Blacksmith's index owns it, it is a director, or the
	// bloc keeps it.
	codeTeardownStrayNotListed = "TEARDOWN_STRAY_NOT_LISTED"
	codeTeardownStrayOwned     = "TEARDOWN_STRAY_OWNED"
	codeTeardownStrayDirector  = "TEARDOWN_STRAY_DIRECTOR"
	codeTeardownStrayKept      = "TEARDOWN_STRAY_KEPT"

	// The delete-stray step.
	codeTeardownStrayDeleteFailed = "TEARDOWN_STRAY_DELETE_FAILED"
)

// The steps of the teardown verbs, by name, beyond render and preflight.
const (
	tdStepInventory       = "inventory"
	tdStepDeleteApp       = "delete-app"
	tdStepDeleteDatabase  = "delete-database"
	tdStepDeleteInstances = "delete-instances"
	tdStepTerminate       = "terminate"
	tdStepSweep           = "sweep"
	tdStepVerify          = "verify"
	tdStepRescueCreateEnv = "rescue-createenv"
	tdStepExportConfig    = "export-config"
	tdStepVerifyRescue    = "verify-rescue"
	tdStepResetMarker     = "reset-marker"
	tdStepRetireRecord    = "retire-vault-record"
	tdStepDeleteEnv       = "delete-env"
	tdStepDeleteStray     = "delete-stray"
)
