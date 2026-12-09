package jobexec

// The verbs that unwind a bloc from Stratos back to its mgmt director, in
// the order they run.
const (
	verbTeardownPlan              = "teardown.plan"
	verbTeardownStratos           = "teardown.stratos"
	verbTeardownOCFAddons         = "teardown.ocf-addons"
	verbTeardownCF                = "teardown.cf"
	verbTeardownBlacksmith        = "teardown.blacksmith"
	verbTeardownMgmtServices      = "teardown.mgmt-services"
	verbTeardownSweepDirectors    = "teardown.sweep-directors"
	verbTeardownOCFBosh           = "teardown.ocf-bosh"
	verbTeardownRescue            = "teardown.rescue"
	verbTeardownMgmtVault         = "teardown.mgmt-vault"
	verbTeardownSweepMgmtDirector = "teardown.sweep-mgmt-director"
	verbTeardownMgmtBosh          = "teardown.mgmt-bosh"
)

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
	codeTeardownSweepFailed          = "TEARDOWN_SWEEP_FAILED"

	// The verify step.
	codeTeardownVerifyFailed = "TEARDOWN_VERIFY_FAILED"
)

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

	// The reset-marker step of teardown.mgmt-vault, and the delete-env step
	// of teardown.mgmt-bosh.
	codeTeardownMarkerResetFailed = "TEARDOWN_MARKER_RESET_FAILED"
	codeTeardownDeleteEnvFailed   = "TEARDOWN_DELETE_ENV_FAILED"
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
	tdStepDeleteEnv       = "delete-env"
)
