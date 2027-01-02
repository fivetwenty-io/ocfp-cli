// Package guestpower starts, shuts down, reboots, and moves a guest of a
// bloc on Proxmox VE. It holds the rules for which guest may take which
// action, and it sends one request and follows what Proxmox VE makes of it.
// Who owns the guest is for the caller to prove first, with the package
// guests.
package guestpower

import "github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"

// Action is a change of a guest's power, or of the node that it is on.
type Action string

// The actions.
const (
	Start    Action = "start"
	Shutdown Action = "shutdown"
	Reboot   Action = "reboot"
	Migrate  Action = "migrate"
)

// ruled is an action on a kind of guest.
type ruled struct {
	kind   guests.Kind
	action Action
}

// allowed is the rule of an action that a guest may take.
const allowed = ""

// rules are the actions that have a rule. An action that has none here is
// refused, so a new kind of guest is protected until somebody decides.
var rules = map[ruled]string{
	{guests.KindBosh, Start}:    allowed,
	{guests.KindBosh, Shutdown}: "BOSH manages this VM and would bring it back, so stop the instance with BOSH",
	{guests.KindBosh, Reboot}:   "BOSH manages this VM, so restart the instance with BOSH",
	{guests.KindBosh, Migrate}:  allowed,

	{guests.KindDirector, Start}:    allowed,
	{guests.KindDirector, Shutdown}: "this is the management director, and every deployment of the bloc depends on it",
	{guests.KindDirector, Reboot}:   "this is the management director, and rebooting it is not allowed for now",
	{guests.KindDirector, Migrate}:  allowed,

	{guests.KindArtifacts, Start}:    allowed,
	{guests.KindArtifacts, Shutdown}: allowed,
	{guests.KindArtifacts, Reboot}:   allowed,
	{guests.KindArtifacts, Migrate}:  "this VM holds the releases of every deployment of the bloc, and moving it is not allowed for now",

	{guests.KindBastion, Start}:    "this is the bastion, which runs this job, so it is running already",
	{guests.KindBastion, Shutdown}: "this is the bastion, and nothing could start it again from here",
	{guests.KindBastion, Reboot}:   "this is the bastion, and a reboot would cut off this job and every other",
	{guests.KindBastion, Migrate}:  allowed,
}

// otherwise is the rule of an action that has none of its own.
const otherwise = "BOSH keeps this guest for its own use, and it is never powered or moved"

// Refusal says why a guest of the kind may not take the action, and is
// empty when it may.
func Refusal(kind guests.Kind, action Action) string {
	why, ok := rules[ruled{kind, action}]
	if !ok {
		return otherwise
	}

	return why
}
