package leftover

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// deploymentTag opens the tag in which the CPI names a VM's deployment.
const deploymentTag = "deployment--"

// ownerTag opens the tag in which the CPI names the director that created a
// VM.
const ownerTag = "bosh-owner--"

// auditVM is the privilege without which Proxmox VE leaves a VM out of its
// lists, and vmsPath the access path that every VM is under.
const (
	auditVM = "VM.Audit"
	vmsPath = "/vms"
)

// nodeName is the form of a Proxmox VE node's name.
var nodeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)

// notInTag is a character that the CPI replaces with a hyphen in a tag.
var notInTag = regexp.MustCompile(`[^A-Za-z0-9-]`)

// VM is a VM of the cluster and the node it belongs to.
type VM struct {
	VMID string
	Node string
}

// tagValue is s as the CPI writes it in a tag, which holds letters, digits,
// and hyphens alone. The case doesn't matter, because Proxmox VE stores tags
// in lower case and hasTag compares them that way.
func tagValue(s string) string {
	return strings.Trim(notInTag.ReplaceAllString(s, "-"), "-")
}

// Deployed lists the VMs that the CPI tagged as part of deployment, in the
// order of the cluster's answer. The cluster keeps a VM in its list while
// the VM is stopped and while its node is down, so an empty list says that
// the cluster knows of none that the token may see. SeesEveryVM says
// whether that is all of them. A list that cannot be read is ErrRead.
func Deployed(ctx context.Context, g Getter, deployment string) ([]VM, error) {
	return tagged(ctx, g, deploymentTag+tagValue(deployment))
}

// OwnedOrDeployed lists, as Deployed does, the VMs that the CPI tagged as
// part of deployment or as owned by the director of directorID. A VM whose
// create was cut off has the owner tag alone. An empty directorID matches no
// owner.
// A parking VM names its director in a director-- tag, so it does not match.
func OwnedOrDeployed(ctx context.Context, g Getter, directorID, deployment string) ([]VM, error) {
	tags := []string{deploymentTag + tagValue(deployment)}
	if id := tagValue(directorID); id != "" {
		tags = append(tags, ownerTag+id)
	}

	return tagged(ctx, g, tags...)
}

// tagged lists the VMs that carry any one of tags.
func tagged(ctx context.Context, g Getter, tags ...string) ([]VM, error) {
	var rows []resource

	err := read(ctx, g, "/cluster/resources", map[string]interface{}{"type": "vm"}, &rows)
	if err != nil {
		return nil, err
	}

	// No answer at all is not an empty list.
	if rows == nil {
		return nil, unexpected("/cluster/resources")
	}

	var out []VM

	for _, r := range rows {
		held := splitTags(r.Tags)
		if r.Type != "qemu" || !slices.ContainsFunc(tags, func(tag string) bool { return hasTag(held, tag) }) {
			continue
		}

		if _, err := r.VMID.Int64(); err != nil || !nodeName.MatchString(r.Node) {
			return nil, unexpected("/cluster/resources")
		}

		out = append(out, VM{VMID: r.VMID.String(), Node: r.Node})
	}

	return out, nil
}

// SeesEveryVM reports whether the token may see every VM of the cluster, so
// that a list without a VM means that there is none. A right that Proxmox
// VE does not carry on to the VMs below the path is not enough.
func SeesEveryVM(ctx context.Context, g Getter) (bool, error) {
	var held map[string]map[string]interface{}

	err := read(ctx, g, "/access/permissions", map[string]interface{}{"path": vmsPath}, &held)
	if err != nil {
		return false, err
	}

	if held == nil {
		return false, unexpected("/access/permissions")
	}

	// The API gives the flag as a number, a text, or a boolean.
	return slices.Contains([]string{"1", "true"}, strings.ToLower(fmt.Sprint(held[vmsPath][auditVM]))), nil
}

// read reads path into out, and is ErrRead when it cannot. It never repeats
// what the server said.
func read(ctx context.Context, g Getter, path string, params map[string]interface{}, out interface{}) error {
	data, err := g.GetCtx(ctx, path, params)
	if err != nil {
		return fmt.Errorf("%w: reading %s failed (%s)", ErrRead, path, Describe(err))
	}

	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("%w: the answer to %s cannot be read", ErrRead, path)
	}

	err = json.Unmarshal(raw, out)
	if err != nil {
		return unexpected(path)
	}

	return nil
}

// unexpected is an answer to path in a form the check does not know.
func unexpected(path string) error {
	return fmt.Errorf("%w: the answer to %s has an unexpected shape", ErrRead, path)
}
