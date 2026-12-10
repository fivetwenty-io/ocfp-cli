package blocenv

// The codes that the Stratos verb refuses with. Each one belongs to one
// step of the verb, so a failed job's code says which step stopped it, and
// none of them ever changes once it ships.
const (
	// CodeStratosConfigMissing is a key the console needs that the bloc's
	// vault lacks, or holds in a form it cannot use.
	CodeStratosConfigMissing = "STRATOS_CONFIG_MISSING"

	// CodeStratosEnvBusy is a CF env that another run or genesis is acting
	// on.
	CodeStratosEnvBusy = "STRATOS_ENV_BUSY"

	// CodeStratosCFNotReady is a CF that has not passed cf.create's gate,
	// or whose exodus lacks the console's UAA client.
	CodeStratosCFNotReady = "STRATOS_CF_NOT_READY"

	// CodeStratosBrokerNotReady is a Blacksmith that has not passed its
	// service step, whose marketplace holds the console's database.
	CodeStratosBrokerNotReady = "STRATOS_BROKER_NOT_READY"

	// CodeStratosIngressNotReady is a CF API name or a console name on
	// the system domain that does not resolve, or a CF API that does not
	// answer where its name resolves, since the console reaches CF
	// through that name.
	CodeStratosIngressNotReady = "STRATOS_INGRESS_NOT_READY"

	// CodeStratosExists is a console this verb already deployed and
	// checked, which still answers. It is final.
	CodeStratosExists = "STRATOS_EXISTS"

	// CodeStratosPreflightFailed is any other failure of the preflight.
	CodeStratosPreflightFailed = "STRATOS_PREFLIGHT_FAILED"

	// CodeStratosDeployFailed is a failure to sign in to CF, to make the
	// console's space, database, or security group, to fetch its release,
	// or of the kit's addon that pushes it.
	CodeStratosDeployFailed = "STRATOS_DEPLOY_FAILED"

	// CodeStratosVerifyFailed is a console that does not answer through
	// HAProxy.
	CodeStratosVerifyFailed = "STRATOS_VERIFY_FAILED"

	// CodeStratosGateFailed is a console app that CF does not report as
	// started and running.
	CodeStratosGateFailed = "STRATOS_GATE_FAILED"
)

// StratosDBPath is where the cf kit's Stratos addon reads the console's
// database connection, under the default secrets base of the CF env env.
func StratosDBPath(env string) string {
	return secretsBase(env, "cf") + "/stratos/db/stratos"
}
