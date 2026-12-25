// Package foundation checks what a person prepares by hand on Proxmox VE
// before OCFP builds a bloc on it: the CPI's token, the privileges the token
// holds, and the datacenter firewall. It reads the Proxmox VE API with the
// bloc's own token and nothing else, and it changes nothing.
package foundation

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// The paths the check reads. The second one answers with the caller's own
// privileges, which any token may read.
const (
	pathVersion     = "/version"
	pathPermissions = "/access/permissions"
	pathFirewall    = "/cluster/firewall/options"
)

// rootPath is the access path that the CPI's role is granted at.
const rootPath = "/"

var (
	// ErrToken is a token that Proxmox VE does not accept.
	ErrToken = errors.New("the bloc's token was refused by Proxmox VE")

	// ErrRead is a read that failed, or that answered with something the
	// check cannot read. A check that could not read never passes.
	ErrRead = errors.New("the check could not read Proxmox VE")
)

// rolePrivileges is the privilege set the CPI needs. The runbook's one list
// works on PVE 8 and PVE 9, so there are no variants for a version.
var rolePrivileges = []string{ //nolint:gochecknoglobals // constant list
	"Datastore.Allocate",
	"Datastore.AllocateSpace",
	"Datastore.AllocateTemplate",
	"Datastore.Audit",
	"Pool.Allocate",
	"Pool.Audit",
	"SDN.Use",
	"Sys.Audit",
	"Sys.Console",
	"Sys.Modify",
	"VM.Allocate",
	"VM.Audit",
	"VM.Backup",
	"VM.Clone",
	"VM.Config.CDROM",
	"VM.Config.Cloudinit",
	"VM.Config.CPU",
	"VM.Config.Disk",
	"VM.Config.HWType",
	"VM.Config.Memory",
	"VM.Config.Network",
	"VM.Config.Options",
	"VM.Console",
	"VM.GuestAgent.Audit",
	"VM.GuestAgent.Unrestricted",
	"VM.Migrate",
	"VM.PowerMgmt",
	"VM.Snapshot",
}

// RolePrivileges returns a copy of the privileges the CPI's role must hold,
// in order.
func RolePrivileges() []string { return slices.Clone(rolePrivileges) }

// Token reads the version of Proxmox VE with the bloc's token, and so
// proves that the API answers and accepts the token. It returns the version.
func Token(ctx context.Context, g leftover.Getter) (string, error) {
	data, err := read(ctx, g, pathVersion)
	if err != nil {
		// The client answers a refused token with one of several types, and
		// each of them can say that it was refused.
		var api interface {
			error
			IsUnauthorized() bool
		}
		if errors.As(err, &api) && api.IsUnauthorized() {
			return "", ErrToken
		}

		return "", err
	}

	version, ok := data["version"].(string)
	if !ok || version == "" {
		return "", unread(pathVersion)
	}

	return version, nil
}

// Missing returns the privileges the token lacks at the root path, in
// order. It asks for what the token itself holds there, so it finds a role
// that lacks a privilege, a missing grant, and a token whose privileges are
// separated from its user's alike.
func Missing(ctx context.Context, g leftover.Getter) ([]string, error) {
	data, err := read(ctx, g, pathPermissions)
	if err != nil {
		return nil, err
	}

	held := map[string]any{}

	if at, ok := data[rootPath]; ok {
		held, ok = at.(map[string]any)
		if !ok {
			return nil, unread(pathPermissions)
		}
	}

	var out []string

	for _, p := range rolePrivileges {
		// Any value means the privilege is granted here, except a zero.
		if v, ok := held[p]; !ok || !on(v) {
			out = append(out, p)
		}
	}

	return out, nil
}

// Firewall reports whether the datacenter firewall is enabled. Proxmox VE
// leaves the option out until someone sets it, and it is off then.
func Firewall(ctx context.Context, g leftover.Getter) (bool, error) {
	data, err := read(ctx, g, pathFirewall)
	if err != nil {
		return false, err
	}

	return on(data["enable"]), nil
}

// on reads a flag, which the API gives as a number, a text, or a boolean.
func on(v any) bool {
	switch s := fmt.Sprint(v); s {
	case "1", "true":
		return true
	default:
		return false
	}
}

// readError is a read that failed. It keeps the cause for the caller to
// ask about, and prints only its class, because the cause's own text can
// carry what the server said.
type readError struct {
	path  string
	cause error
}

func (e *readError) Error() string {
	return fmt.Sprintf("%s: %s (%s)", ErrRead, e.path, leftover.Describe(e.cause))
}

func (e *readError) Unwrap() []error { return []error{ErrRead, e.cause} }

func unread(path string) error {
	return fmt.Errorf("%w: %s answered in a form the check does not know", ErrRead, path)
}

func read(ctx context.Context, g leftover.Getter, path string) (map[string]any, error) {
	data, err := g.GetCtx(ctx, path, nil)
	if err != nil {
		return nil, &readError{path: path, cause: err}
	}

	out, ok := data.(map[string]any)
	if !ok {
		return nil, unread(path)
	}

	return out, nil
}
