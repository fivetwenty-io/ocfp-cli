package blocenv

// The codes that the platform services verbs refuse with. Each one belongs
// to one step of the verbs, so a failed job's code says which step stopped
// it, and none of them ever changes once it ships. A code shared by both
// tiers belongs to the step of the same name in each.
const (
	// CodeServicesConfigMissing is a key a service env file needs that the
	// bloc config or vault lacks, or holds in a form it cannot use.
	CodeServicesConfigMissing = "SERVICES_CONFIG_MISSING"

	// CodeServicesJumpboxUsersInvalid is a jumpbox users value that is
	// malformed, or that names a user or a key the jumpbox cannot take.
	CodeServicesJumpboxUsersInvalid = "SERVICES_JUMPBOX_USERS_INVALID"

	// CodeServicesJumpboxPrivateKey is a jumpbox users value that holds
	// private key material, where only public keys belong.
	CodeServicesJumpboxPrivateKey = "SERVICES_JUMPBOX_PRIVATE_KEY"

	// CodeServicesEnvHandEdited is a service env file that was not
	// generated, or was changed after it was.
	CodeServicesEnvHandEdited = "SERVICES_ENV_HAND_EDITED"

	// CodeServicesEnvBusy is a services tier that another run, or a genesis
	// process, is acting on.
	CodeServicesEnvBusy = "SERVICES_ENV_BUSY"

	// CodeServicesDirectorDown is a director that does not answer, so the
	// tier's services cannot be deployed through it.
	CodeServicesDirectorDown = "SERVICES_DIRECTOR_DOWN"

	// CodeServicesVaultNotMigrated is a services deploy asked of a bloc
	// whose vault-migrated marker is missing, so the services' secrets
	// would land in the inception vault.
	CodeServicesVaultNotMigrated = "SERVICES_VAULT_NOT_MIGRATED"

	// CodeServicesCFNotReady is an ocf tier deploy asked of a bloc whose
	// Cloud Foundry has not passed its gate, or whose OCF director no
	// longer lists it. The broker's registration and the autoscaler's
	// binding both need CF.
	CodeServicesCFNotReady = "SERVICES_CF_NOT_READY"

	// CodeServicesBucketsMissing is a mgmt tier deploy on a bloc whose
	// artifacts store lacks the SHIELD buckets.
	CodeServicesBucketsMissing = "SERVICES_BUCKETS_MISSING"

	// CodeServicesApproleDenied is a mgmt tier deploy whose bastion safe
	// target may not run the kits' setup-approle addon.
	CodeServicesApproleDenied = "SERVICES_APPROLE_DENIED"

	// CodeServicesExists is a services tier that this verb already built
	// and checked, and whose director still lists every service.
	CodeServicesExists = "SERVICES_EXISTS"

	// CodeServicesMissing is a services update asked of a tier whose
	// director no longer lists every service, or whose first deploy did not
	// finish.
	CodeServicesMissing = "SERVICES_MISSING"

	// CodeServicesStateMissing is a services create of a tier with a
	// service that the director lists and this host holds no record of
	// deploying, unless the request adopts it. It is also either services
	// verb of a tier with a service that the director does not list and does
	// not let the login ask about.
	CodeServicesStateMissing = "SERVICES_STATE_MISSING"

	// CodeServicesPreflightFailed is a check of the preflight that failed
	// and has no code of its own.
	CodeServicesPreflightFailed = "SERVICES_PREFLIGHT_FAILED"

	// CodeServicesDNSAliasesFailed is a read or an upload of the OCF
	// director's runtime config of bosh-dns aliases that failed.
	CodeServicesDNSAliasesFailed = "SERVICES_DNS_ALIASES_FAILED"

	// The codes of the service steps, one per service, for a deploy, an
	// addon, or a check from the director side that failed.
	CodeServicesShieldFailed     = "SERVICES_SHIELD_FAILED"
	CodeServicesPrometheusFailed = "SERVICES_PROMETHEUS_FAILED"
	CodeServicesDoomsdayFailed   = "SERVICES_DOOMSDAY_FAILED"
	CodeServicesConcourseFailed  = "SERVICES_CONCOURSE_FAILED"
	CodeServicesJumpboxFailed    = "SERVICES_JUMPBOX_FAILED"
	CodeServicesBlacksmithFailed = "SERVICES_BLACKSMITH_FAILED"
	CodeServicesAutoscalerFailed = "SERVICES_AUTOSCALER_FAILED"
	CodeServicesSchedulerFailed  = "SERVICES_SCHEDULER_FAILED"

	// CodeServicesForgeNetworksUnplaced is a forge service network that
	// Blacksmith's features turn on and that the ocf tier's ocfp-1
	// reserved-ips record cannot give a range: the record's available band
	// has no room for it, the record holds only half of a range, or the
	// new range would share addresses with a key the record holds. The
	// Blacksmith step refuses with it before it deploys Blacksmith.
	CodeServicesForgeNetworksUnplaced = "SERVICES_FORGE_NETWORKS_UNPLACED"

	// CodeServicesGateFailed is a services tier that did not pass the
	// final checks.
	CodeServicesGateFailed = "SERVICES_GATE_FAILED"
)
