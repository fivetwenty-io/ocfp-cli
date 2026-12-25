package blocenv

import (
	"path"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// The services of the ocf tier, in the order they deploy. The broker's
// static is the one the tiered reserved-IP map gives it in the ocf scope.
// The autoscaler and the scheduler take dynamic addresses and read the
// rest of what they need from the CF deployment's exodus.
//
//nolint:gochecknoglobals // the tier's fixed table
var ocfServices = []serviceSpec{
	{
		// The broker's stemcell version flows into its forge plans, where
		// YAML reads a version such as 1.460 as 1.46, so the kit's own
		// latest stands. The postgresql forge serves the Stratos console's
		// database. The cf-haproxy-ca feature trusts the CF kit's
		// self-signed haproxyCA, which every bloc's CF presents on
		// HAProxy, so the broker can verify CF's API.
		name: "blacksmith", kit: "blacksmith", version: "1.6.5", code: CodeServicesBlacksmithFailed,
		subnet: "ocfp-1", staticKey: "blacksmith_ip", fqdns: []string{"blacksmith"},
		features: []string{"ocfp", "valkey", "postgresql", "cf-haproxy-ca"}, latestStemcell: true,
		envScale: true,
	},
	{
		name: "autoscaler", kit: "cf-app-autoscaler", version: "5.1.1", code: CodeServicesAutoscalerFailed,
		features: []string{"ocfp", "internal-db"}, addressLinks: true, cfParams: true,
	},
	{
		// From kit 2.1.0 on, the scheduler verifies the certificate of
		// CF's API and stops at startup when it cannot. The CF kit's
		// self-signed haproxyCA signed it, so the env file names that CA.
		// An earlier kit ignores the param.
		name: "scheduler", kit: "scheduler", version: "1.1.1", code: CodeServicesSchedulerFailed,
		features: []string{"ocfp", "internal-postgres"}, cfParams: true, cfCACerts: true,
	},
}

// RenderServicesOCF renders the env file of each ocf tier service, the
// <bloc>-ocf env in the service's own repository, which the OCF director
// deploys. It also returns HAProxy's static and the system domain, which
// the broker's registration and the autoscaler's binding reach CF through.
// Its refusals are those of RenderServicesMgmt, for the ocf scope.
func RenderServicesOCF(in ServicesInputs) (RenderedServices, error) {
	out, err := renderServices(in, vault.OCFEnvType, OCFSuffix, ocfDirectorIP, ocfServices)
	if err != nil {
		return RenderedServices{}, err
	}

	r := renderer{in: in.Inputs, code: CodeServicesConfigMissing}
	ocf := r.scope(vault.OCFEnvType)

	out.HAProxyIP, err = r.vaultString(path.Join(ocf, "net", "subnets", OCFSubnet, "reserved-ips"), "haproxy_ip")
	if err != nil {
		return RenderedServices{}, err
	}

	out.SystemDomain, err = r.vaultString(path.Join(ocf, "fqdns"), "system")
	if err != nil {
		return RenderedServices{}, err
	}

	return out, nil
}

// ocfDirectorIP reads the OCF director's address from the ocf scope.
func ocfDirectorIP(r renderer) (string, error) {
	return r.vaultString(path.Join(r.scope(vault.OCFEnvType), "net", "subnets", OCFSubnet, "reserved-ips"), "bosh_ip")
}
