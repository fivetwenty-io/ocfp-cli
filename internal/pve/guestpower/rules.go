// Package guestpower starts, shuts down, reboots, moves, and backs up a guest
// of a bloc on Proxmox VE. It holds the rules for which guest may take which
// action, and it sends one request and follows what Proxmox VE makes of it.
// Who owns the guest is for the caller to prove first, with the package
// guests.
package guestpower

import "github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"

// Action is a change of a guest's power or of the node that it is on, or a
// backup of it.
type Action string

// The actions.
const (
	Start    Action = "start"
	Shutdown Action = "shutdown"
	Reboot   Action = "reboot"
	Migrate  Action = "migrate"
	Backup   Action = "backup"
)

// ruled is an action on a kind of guest.
type ruled struct {
	kind   guests.Kind
	action Action
}

// allowed is the rule of an action that a guest may take.
const allowed = ""

// holderRule is why a disk holder takes no action at all.
const holderRule = "this VM keeps the bloc's data disks until the next bootstrap takes them back, " +
	"and it is never powered, moved, or backed up"

// rules are the actions that have a rule. An action that has none here is
// refused, so a new kind of guest is protected until somebody decides.
var rules = map[ruled]string{
	{guests.KindBosh, Start}:    allowed,
	{guests.KindBosh, Shutdown}: "BOSH manages this VM and would bring it back, so stop the instance with BOSH",
	{guests.KindBosh, Reboot}:   "BOSH manages this VM, so restart the instance with BOSH",
	{guests.KindBosh, Migrate}:  allowed,
	{guests.KindBosh, Backup}:   "BOSH manages this VM and makes it anew when it is lost, so back up the data of its deployment with that deployment's own tools",

	{guests.KindDirector, Start}:    allowed,
	{guests.KindDirector, Shutdown}: "this is the management director, and every deployment of the bloc depends on it",
	{guests.KindDirector, Reboot}:   "this is the management director, and rebooting it is not allowed for now",
	{guests.KindDirector, Migrate}:  allowed,
	{guests.KindDirector, Backup}:   "this is the management director, and its data isn't backed up this way",

	{guests.KindArtifacts, Start}:    allowed,
	{guests.KindArtifacts, Shutdown}: allowed,
	{guests.KindArtifacts, Reboot}:   allowed,
	{guests.KindArtifacts, Migrate}:  allowed,
	{guests.KindArtifacts, Backup}:   allowed,

	{guests.KindHolder, Start}:    holderRule,
	{guests.KindHolder, Shutdown}: holderRule,
	{guests.KindHolder, Reboot}:   holderRule,
	{guests.KindHolder, Migrate}:  holderRule,
	{guests.KindHolder, Backup}:   holderRule,

	{guests.KindBastion, Start}:    "this is the bastion, which runs this job, so it is running already",
	{guests.KindBastion, Shutdown}: "this is the bastion, and nothing could start it again from here",
	{guests.KindBastion, Reboot}:   "this is the bastion, and a reboot would cut off this job and every other",
	{guests.KindBastion, Migrate}:  allowed,
	{guests.KindBastion, Backup}:   "this is the bastion, and a backup of it would hold every credential of the bloc, so it is not allowed for now",
}

// otherwise is the rule of an action that has none of its own.
const otherwise = "BOSH keeps this guest for its own use, and it is never powered, moved, or backed up"

// Refusal says why a guest of the kind may not take the action, and is
// empty when it may.
func Refusal(kind guests.Kind, action Action) string {
	why, ok := rules[ruled{kind, action}]
	if !ok {
		return otherwise
	}

	return why
}
