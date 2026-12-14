package blocenv

import "github.com/fivetwenty-io/ocfp-cli/internal/vault"

// The services of the mgmt tier, in the order they deploy. SHIELD goes
// first, so that its runtime config reaches every later deploy. Each
// static is the one the tiered reserved-IP map gives the service in the
// mgmt scope, which the kit reads from the subnet named here.
//
//nolint:gochecknoglobals // the tier's fixed table
var mgmtServices = []serviceSpec{
	{
		// The kit registers no SHIELD store, since a store is a runtime
		// object of the SHIELD core. The services run registers it: the
		// bloc's artifacts store through the s3 plugin, or, on a bloc
		// with none, the webdav store that webdav-store runs on the
		// SHIELD VM. Its runtime-config addon keeps the agent off the
		// bloc's agent-excluded deployments, which 2.3.0 first reads.
		name: "shield", kit: "shield", version: "2.3.0", code: CodeServicesShieldFailed,
		subnet: "ocfp-0", staticKey: "shield_ip", fqdns: []string{"shield"},
		features: []string{"ocfp"}, localFeatures: []string{"webdav-store"}, envScale: true,
		agentExclude: true,
	},
	{
		name: "prometheus", kit: "prometheus", version: "3.0.1", code: CodeServicesPrometheusFailed,
		subnet: "ocfp-0", staticKey: "prometheus_ip", fqdns: []string{"prometheus", "grafana", "alertmanager"},
		features: []string{"ocfp", "self-signed-cert"}, envScale: true,
	},
	{
		name: "doomsday", kit: "doomsday", version: "1.1.0", code: CodeServicesDoomsdayFailed,
		subnet: "ocfp-1", staticKey: "doomsday_ip",
		features: []string{"ocfp"},
	},
	{
		name: "concourse", kit: "concourse", version: "6.0.0", code: CodeServicesConcourseFailed,
		subnet: "ocfp-0", staticKey: "concourse_ip", fqdns: []string{"concourse"},
		features: []string{"ocfp", "internal-db", "self-signed-cert", "prometheus"}, addressLinks: true, envScale: true,
	},
	{
		// The kit reads the subnet from params.ocfp_subnet, which it
		// defaults to ocfp-1. Its logins are the inputs' jumpbox users.
		name: "jumpbox", kit: "jumpbox", version: "3.1.0", code: CodeServicesJumpboxFailed,
		subnet: "ocfp-1", staticKey: "jumpbox_ip",
		features: []string{"ocfp"}, users: true,
	},
}

// RenderServicesMgmt renders the env file of each mgmt tier service, the
// <bloc>-mgmt env in the service's own repository, which the mgmt
// director deploys. The kits read their statics and fqdns from the mgmt
// scope of the bloc's vault, so the render only checks that vault holds
// what each kit reads. A key that is missing, or held in a form it cannot
// use, is a refusal with CodeServicesConfigMissing. An error that is not a
// refusal is a vault read that failed.
func RenderServicesMgmt(in ServicesInputs) (RenderedServices, error) {
	return renderServices(in, vault.MgmtEnvType, MgmtSuffix, renderer.mgmtDirectorIP, mgmtServices)
}
