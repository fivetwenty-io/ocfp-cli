package jobexec

import (
	"context"
	"fmt"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshaccess"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestpower"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
)

// pveMoveTime is how long a move is followed. It copies the memory of a
// guest that runs, which takes long for a big and busy one.
const pveMoveTime = time.Hour

// whereTime bounds the last look for a guest whose move ended badly.
const whereTime = 10 * time.Second

// heldText says what holds a guest on its node.
var heldText = map[guests.Held]string{ //nolint:gochecknoglobals // a table
	guests.HeldHA:      "the high availability manager of Proxmox VE looks after it and would move it back",
	guests.HeldVolume:  "it has a disk, an ISO, or a snapshot on a storage that only its node has",
	guests.HeldDevice:  "it uses a device of its node",
	guests.HeldSnippet: "it reads a snippet from a storage that only its node has when it starts",
	guests.HeldState:   "it is neither running nor stopped",
}

// reasonText says why a guest can't go to a node. None of it holds a
// figure, since the node may hold the guests of others.
var reasonText = map[guests.Reason]string{ //nolint:gochecknoglobals // a table
	guests.ReasonOffline: "the node isn't online",
	guests.ReasonNoRoom:  "the node has no room for it",
	guests.ReasonStorage: "a storage that it uses doesn't work there",
	guests.ReasonBridge:  "a bridge that it uses doesn't exist there",
	guests.ReasonCPU:     "it runs on a copy of its node's CPU, and that node has another one",
	guests.ReasonUnread:  "the node didn't answer one of the checks",
	guests.ReasonRefused: "Proxmox VE itself rules that node out",
}

// askIdle asks the director name whether nothing is going on in the
// deployment, or anywhere when deployment is empty.
func askIdle(ctx context.Context, o boshaccess.Options, name, deployment string) (bool, error) {
	d, err := oneDirector(ctx, o, name)
	if err != nil {
		return false, err
	}

	return boshaccess.Idle(ctx, d, deployment) //nolint:wrapcheck // the caller names only its class
}

// targeted reports whether the request has the node that the action takes.
func (s pvePower) targeted() bool {
	if s.action != guestpower.Migrate {
		return s.target == ""
	}

	return guests.IsNode(s.target)
}

// word is what a message calls the action.
func (s pvePower) word() string {
	switch s.action {
	case guestpower.Migrate:
		return "move"
	case guestpower.Backup:
		return "back up"
	case guestpower.Start, guestpower.Shutdown, guestpower.Reboot:
	}

	return string(s.action)
}

// movable refuses a move that Proxmox VE would fail, or after which the
// guest couldn't run as it did. It also refuses one while the guest's
// director is at work, since that work would then lose the guest.
func (x *pvePowerRun) movable(ctx context.Context) error {
	if x.s.action != guestpower.Migrate {
		return nil
	}

	if x.guest.Node == x.s.target {
		return mgmtenv.Refuse(codePVETargetRefused, "VM %d is on node %s already", x.vmid, x.s.target)
	}

	err := x.undisturbed(ctx)
	if err != nil {
		return err
	}

	move, err := guests.ReadMove(ctx, x.pve, x.guest.Guest, x.s.target)

	switch {
	case err != nil:
		return pveRefused(err)
	case move.Held == guests.HeldHA:
		return mgmtenv.Refuse(codePVEGuestProtected, "VM %d can't be moved: %s", x.vmid, heldText[move.Held])
	case move.Held != "":
		return mgmtenv.Refuse(codePVETargetRefused, "VM %d can't be moved: %s", x.vmid, heldText[move.Held])
	case len(move.Targets) != 1:
		return mgmtenv.Refuse(codePVETargetRefused, "the cluster has no node %s", x.s.target)
	case move.Targets[0].Reason != "":
		return mgmtenv.Refuse(codePVETargetRefused, "VM %d can't go to node %s: %s", x.vmid, x.s.target, reasonText[move.Targets[0].Reason])
	}

	return nil
}

// undisturbed refuses while the director of a BOSH VM works on its
// deployment, and while a management director that is to be moved works on
// anything. A director that is stopped does no work.
func (x *pvePowerRun) undisturbed(ctx context.Context) error {
	deployment := x.guest.Deployment

	switch x.guest.Kind {
	case guests.KindBosh:
	case guests.KindDirector:
		if x.guest.State == guests.StateStopped {
			return nil
		}

		deployment = ""
	case guests.KindArtifacts, guests.KindBastion, guests.KindHolder, guests.KindParker, guests.KindStemcell:
		return nil
	}

	idle, err := x.s.idle(ctx, x.guest.Director, deployment)

	switch {
	case err != nil:
		return mgmtenv.Refuse(codePVEDirectorUnread, "the director %s didn't say whether it is at work, so this run left VM %d where it is", x.guest.Director, x.vmid)
	case !idle:
		return mgmtenv.Refuse(codePVEDirectorBusy, "the director %s is at work, and a move of VM %d could break that", x.guest.Director, x.vmid)
	}

	return nil
}

// send asks Proxmox VE for the action once.
func (x *pvePowerRun) send(ctx context.Context) (string, error) {
	if x.s.action == guestpower.Backup {
		return x.sendBackup(ctx)
	}

	if x.s.action == guestpower.Migrate {
		return guestpower.SendMove(ctx, x.pve, x.guest.Node, x.vmid, x.s.target, x.guest.State == guests.StateRunning) //nolint:wrapcheck // the caller reads its code
	}

	return guestpower.Send(ctx, x.pve, x.s.action, x.guest.Node, x.vmid) //nolint:wrapcheck // the caller reads its code
}

// whereabouts says where the guest of a move that didn't end well is, and
// is empty for another action. It still looks when ctx has ended.
func (x *pvePowerRun) whereabouts(ctx context.Context) string {
	if x.s.action != guestpower.Migrate {
		return ""
	}

	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), whereTime)
	defer stop()

	guest, proved, err := guests.Look(ctx, x.pve, x.id, x.vmid)
	if err != nil || !proved {
		return fmt.Sprintf(" It was on node %s before, and nobody can say where it is now.", x.guest.Node)
	}

	return fmt.Sprintf(" Proxmox VE now shows it on node %s.", guest.Node)
}

// arrived reads the guest on the node that it was moved to.
func (x *pvePowerRun) arrived(ctx context.Context) (string, int, error) {
	err := guestpower.VerifyMove(ctx, x.pve, x.s.target, x.vmid, x.guest.State, x.s.verify)
	if err != nil {
		return "", 0, mgmtenv.Refuse(string(guestpower.CodeOutcomeUnknown), "Proxmox VE ended the move of VM %d, and the VM isn't on node %s as it was before, so look at it before asking again.%s", x.vmid, x.s.target, x.whereabouts(ctx))
	}

	said := fmt.Sprintf("VM %d is on node %s and %s", x.vmid, x.s.target, x.guest.State)

	// Some commands leave the bastion alone when it isn't on the node in the
	// bloc's config. The artifacts VM doesn't change what that node should be.
	if x.guest.Kind == guests.KindBastion && x.region != x.s.target {
		said += fmt.Sprintf("; set region to %s in the bloc's config, because some commands of ocfp refuse a VM on another node", x.s.target)
	}

	return said, 0, nil
}
