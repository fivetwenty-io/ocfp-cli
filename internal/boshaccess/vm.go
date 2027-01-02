package boshaccess

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/fivetwenty-io/boshapi/pkg/boshapi"
	"github.com/fivetwenty-io/boshapi/pkg/boshclient"
)

// The bounds of one search of a director for a VM.
const (
	vmAskTime  = 10 * time.Second
	vmTime     = 60 * time.Second
	vmMaxBytes = 8 << 20
)

// lockDeployment is the type of the lock that a director holds on a
// deployment while it changes it.
const lockDeployment = "deployment"

// ErrDirectorUnread is a director that did not answer, or refused, a read.
// It carries nothing the director said.
var ErrDirectorUnread = errors.New("the director did not answer the read")

// VMStanding is what a director says of one VM.
type VMStanding struct {
	// Deployment is the deployment that lists the VM. It is empty when no
	// deployment does.
	Deployment string

	// CID is the VM's CID as the director records it.
	CID string

	// Current says that the VM is the one its instance uses. An instance can
	// have a second VM for a while, which a deploy makes before it deletes
	// the first.
	Current bool

	// Locked says that the director holds a lock on the deployment.
	Locked bool
}

// FindVM asks the director d for the VM whose CID is accepts, with the
// director's read-only client. It starts no task. Any read that fails is
// ErrDirectorUnread, because a deployment that can't be read might be the
// VM's.
func FindVM(ctx context.Context, d Director, is func(cid string) bool) (VMStanding, error) {
	ctx, cancel := context.WithTimeout(ctx, vmTime)
	defer cancel()

	api, err := boshclient.New(ctx, &boshapi.Config{
		DirectorURL: d.URL, ClientID: d.ClientID, ClientSecret: d.ClientSecret,
		TokenURL: d.UAAURL + "/oauth/token", CACert: d.CACert + "\n" + d.UAACACert,
		MaxResponseBytes: vmMaxBytes, HTTPTimeout: vmAskTime, UserAgent: "ocfp",
	})
	if err != nil {
		return VMStanding{}, ErrDirectorUnread
	}

	deployments, err := api.Deployments().List(ctx, nil)
	if err != nil {
		return VMStanding{}, ErrDirectorUnread
	}

	var out VMStanding

	for _, dep := range deployments {
		vms, err := api.VMs().List(ctx, dep.Name)
		if err != nil {
			return VMStanding{}, ErrDirectorUnread
		}

		if i := slices.IndexFunc(vms, func(v boshapi.VM) bool { return is(v.CID) }); i >= 0 {
			out = VMStanding{Deployment: dep.Name, CID: vms[i].CID, Current: vms[i].Active}

			break
		}
	}

	if out.Deployment == "" {
		return out, nil
	}

	locks, err := api.Locks().List(ctx)
	if err != nil {
		return VMStanding{}, ErrDirectorUnread
	}

	out.Locked = slices.ContainsFunc(locks, func(l boshapi.Lock) bool {
		return l.Type == lockDeployment && slices.Contains(l.Resource, out.Deployment)
	})

	return out, nil
}
