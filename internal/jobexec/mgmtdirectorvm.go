package jobexec

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
)

// mgmtNoStateDoc is where the docs say what to do about a director whose
// create-env state is gone.
const mgmtNoStateDoc = "see 'A management director with no state' in docs/deployment-records.md in the ocfp-cli repository"

// errNoPVEReader is a preflight that was given no way to read Proxmox VE.
var errNoPVEReader = errors.New("no reader of the Proxmox VE API to look for an earlier director with")

// hostPVE returns a reader of the Proxmox VE API that c names. It reaches
// nothing until the first read.
func hostPVE(c pvepool.Conn) (leftover.Getter, error) {
	client, err := pvepool.Dial(c)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller names only its class
	}

	return client, nil
}

// checkNoDirectorVM refuses with MGMT_VM_EXISTS when Proxmox VE still has a
// VM that the CPI tagged as the env's director, and with MGMT_VM_UNKNOWN
// when Proxmox VE does not say. It runs for an env with no create-env state
// whose director's address is silent, where create-env would build a new
// director. An old one can be silent there because its node is down, and the
// CPI looks only at the VMs of nodes that are up.
//
// Proxmox VE leaves the VMs a token may not see out of its list without a
// word. Such a token has to be able to build a first director, so the check
// then returns a warning and no refusal. It reads, and changes nothing.
func (p mgmtPreflight) checkNoDirectorVM(ctx context.Context) (string, error) {
	if p.pve == nil {
		return "", errNoPVEReader
	}

	g, err := p.pve()
	if err != nil {
		return "", p.vmUnknown(ctx, err)
	}

	vms, err := leftover.Deployed(ctx, g, p.paths.env+"-"+mgmtRepo)
	if err != nil {
		return "", p.vmUnknown(ctx, err)
	}

	if len(vms) > 0 {
		at := make([]string, 0, len(vms))
		for _, vm := range vms {
			at = append(at, "VM "+vm.VMID+" on node "+vm.Node)
		}

		return "", mgmtenv.Refuse(mgmtenv.CodeVMExists,
			"Proxmox VE still has %s, tagged as the management director of %s, but no create-env state for it is left, so this job would build a second director. Nothing was changed. Bring that VM back and recover its state, and don't delete it, since its disk holds the director's database; %s",
			strings.Join(at, ", "), p.paths.env, mgmtNoStateDoc)
	}

	all, err := leftover.SeesEveryVM(ctx, g)
	if err != nil {
		return "", p.vmUnknown(ctx, err)
	}

	if !all {
		return "the bloc's Proxmox VE token cannot see every VM, so this run could not check that no earlier director of " + p.paths.env +
			" is left on a node that is down; grant the token VM.Audit on /vms, with propagation, to have it checked", nil
	}

	return "", nil
}

// vmUnknown is the refusal of a Proxmox VE that did not say, or ctx's end.
// It names the class of the failure and no address or answer.
func (p mgmtPreflight) vmUnknown(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("look for an earlier director of %s: %w", p.paths.env, ctx.Err())
	}

	why := leftover.Describe(err)
	if errors.Is(err, leftover.ErrRead) {
		why = err.Error()
	}

	return mgmtenv.Refuse(mgmtenv.CodeVMUnknown,
		"no create-env state for the management director of %s was found, and Proxmox VE did not say whether an earlier director's VM is still there: %s. Nothing was changed. Check that the Proxmox VE API answers and run this job again; %s",
		p.paths.env, why, mgmtNoStateDoc)
}
