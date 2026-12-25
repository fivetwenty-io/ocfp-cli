package jobexec

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// forgeSubnet is the ocf tier's logical subnet whose reserved-ips record
// holds the forge service networks' ranges, the one Blacksmith's kit names
// as their dynamic subnet.
const forgeSubnet = "ocfp-1"

// forgeRanges makes sure the ocf tier's ocfp-1 reserved-ips record holds a
// range for every forge service network before Blacksmith deploys. The
// Blacksmith kit builds each forge's network from that record alone, so a
// network without its _a and _b markers renders with no subnet and the
// forge's deployments have nowhere to go.
//
// It adds only the keys the record lacks, with the addresses `ocfp vault
// populate reserved-ips` derives for them, so a run on a bloc whose record
// holds every range writes nothing and a recorded range never moves. It
// refuses, and writes nothing, when a forge Blacksmith turns on has no room
// in the record's band, or when the record holds half of a range or a new
// range would share addresses with a key it holds. A forge Blacksmith does
// not turn on that has no room is only logged.
func (x *servicesRun) forgeRanges(_ context.Context, svc blocenv.RenderedService) error {
	p := path.Join(vault.SecretPrefix, vault.ConfigPrefix, x.in.Bloc, vault.OCFEnvType, "net", "subnets", forgeSubnet, "reserved-ips")

	record, err := x.in.Vault.GetAll(p)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeServicesForgeNetworksUnplaced,
			"the reserved-ips record at %s cannot be read from the bloc's vault; ocfp vault populate reserved-ips writes it", p)
	}

	plan, err := vault.ForgeReservations(record)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodeServicesForgeNetworksUnplaced,
			"the reserved-ips record at %s cannot take every forge range (%v); fix the keys it names, then run this verb again", p, err)
	}

	var needed, spare []string

	for _, network := range plan.Unplaced {
		if slices.Contains(svc.ForgeNetworks, network) {
			needed = append(needed, network)
		} else {
			spare = append(spare, network)
		}
	}

	if len(needed) > 0 {
		return mgmtenv.Refuse(blocenv.CodeServicesForgeNetworksUnplaced,
			"the available band of the reserved-ips record at %s has no room for the %s range that %s turns on; widen the band or record the range by hand, then run this verb again",
			p, strings.Join(needed, ", "), svc.Deployment)
	}

	if len(spare) > 0 {
		err = x.j.Log("stdout", fmt.Sprintf("the available band at %s has no room for %s, which %s does not turn on, so they get no range",
			p, strings.Join(spare, ", "), svc.Deployment))
		if err != nil {
			return err
		}
	}

	if len(plan.Add) == 0 {
		return x.j.Log("stdout", "the bloc's vault holds a range for each forge service network at "+p)
	}

	err = x.s.writeSecret(x.in.Bloc, p, plan.Add)
	if err != nil {
		return vaultRefusal(err, mgmtenv.Refuse(svc.Code, "the forge ranges could not be written to %s in the bloc's vault", p))
	}

	return x.j.Log("stdout", "wrote the ranges of "+forgeRangesWritten(plan.Add)+" to "+p)
}

// forgeRangesWritten names each forge network that add holds a key of,
// with its range when add holds one, in name order.
func forgeRangesWritten(add map[string]any) string {
	var networks []string

	for key := range add {
		network := key[:strings.LastIndex(key, "_")]
		if !slices.Contains(networks, network) {
			networks = append(networks, network)
		}
	}

	slices.Sort(networks)

	out := make([]string, 0, len(networks))

	for _, network := range networks {
		low, hasLow := add[network+"_a"].(string)
		high, _ := add[network+"_b"].(string)

		if hasLow {
			out = append(out, fmt.Sprintf("%s (%s to %s, both exclusive)", network, low, high))
		} else {
			out = append(out, network+" (its _static key)")
		}
	}

	return strings.Join(out, ", ")
}
