package jobexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
	"github.com/fivetwenty-io/ocfp-cli/internal/pvepool"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// wholeVar is a manifest value that is one bosh variable of a plain name and
// nothing else.
var wholeVar = regexp.MustCompile(`^\(\(([A-Za-z0-9_-]+)\)\)$`)

// pveProps are the CPI properties that the connection is made of.
var pveProps = []string{"host", "port", "user", "password", "api_token", "verify_ssl"}

// checkLeftoverVM reads the cluster's VMs once for one that the mgmt
// director left behind, and refuses when there is one, or when Proxmox VE
// does not say. bosh delete-env deletes only the VM that its state names, so
// a VM of a create that was canceled or failed can outlive it. The read uses
// the connection of the rescued manifest and vars, and changes nothing. What
// it could not see goes to the job as a warning.
func (x *teardownRun) checkLeftoverVM(ctx context.Context) error {
	conn, why := x.rescuedPVEConn()
	if why != "" {
		return x.leftoverUnknown(ctx, why)
	}

	directorID, ok := x.rescuedDirectorID()
	if !ok {
		return x.leftoverUnknown(ctx, "the rescued state in "+x.rescue.Dir+" can't be read")
	}

	g, err := x.t.pve(conn)
	if err != nil {
		return x.leftoverUnknown(ctx, "no client of its API could be built ("+leftover.Describe(err)+")")
	}

	vms, err := leftover.OwnedOrDeployed(ctx, g, directorID, x.mgmt+"-"+mgmtRepo)
	if err != nil {
		return x.leftoverUnknown(ctx, pveWhy(err))
	}

	if len(vms) > 0 {
		at := make([]string, 0, len(vms))
		for _, vm := range vms {
			at = append(at, "VM "+vm.VMID+" on node "+vm.Node)
		}

		return mgmtenv.Refuse(codeTeardownVerifyFailed,
			"Proxmox VE still has %s, tagged as the mgmt director's, though bosh delete-env has run; it may be left from a canceled or failed create. Nothing was retired or recorded as deleted. On Proxmox VE, check what it is before anything is done to it, then run this job again",
			strings.Join(at, ", "))
	}

	all, err := leftover.SeesEveryVM(ctx, g)
	if err != nil {
		return x.leftoverUnknown(ctx, pveWhy(err))
	}

	var blind []string

	if !all {
		blind = append(blind, "the Proxmox VE token in the rescued manifest cannot see every VM")
	}

	if directorID == "" {
		blind = append(blind, "the rescued state has no director_id, so no VM could be matched by its owner tag")
	}

	if len(blind) == 0 {
		return nil
	}

	msg := fmt.Sprintf("the check for a VM that the mgmt director left behind is incomplete, since %s; check from your own machine with ocfp --bloc %s teardown pve-check",
		strings.Join(blind, ", and "), x.bloc)

	err = x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: tdStepVerify, Message: msg})
	if err != nil {
		return err
	}

	return x.j.Log("stderr", msg)
}

// leftoverUnknown refuses a run that could not check Proxmox VE. why holds
// no text of the server's and no value of the manifest or vars.
func (x *teardownRun) leftoverUnknown(ctx context.Context, why string) error {
	if ctx.Err() != nil {
		return fmt.Errorf("look for a VM that the mgmt director left behind: %w", ctx.Err())
	}

	return mgmtenv.Refuse(codeTeardownVerifyFailed,
		"could not check Proxmox VE for a VM that the mgmt director left behind: %s. Nothing was retired or recorded as deleted. Run this job again once Proxmox VE can be checked", why)
}

// pveWhy is what a message may say of a failed read.
func pveWhy(err error) string {
	if errors.Is(err, leftover.ErrRead) {
		return err.Error()
	}

	return leftover.Describe(err)
}

// rescuedFile reads a file of the rescue.
func (x *teardownRun) rescuedFile(name string) ([]byte, bool) {
	p, ok := x.rescue.file(name)
	if !ok {
		return nil, false
	}

	b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the rescue, under its own directory

	return b, err == nil
}

// rescuedDirectorID is the director_id of the rescued create-env state,
// which the CPI writes in the owner tag of the director's VM. It is empty
// when the state holds none.
func (x *teardownRun) rescuedDirectorID() (string, bool) {
	b, ok := x.rescuedFile(x.mgmt + "-state.json")
	if !ok {
		return "", false
	}

	var st struct {
		DirectorID string `json:"director_id"`
	}

	if json.Unmarshal(b, &st) != nil {
		return "", false
	}

	return strings.TrimSpace(st.DirectorID), true
}

// rescuedPVEConn is the connection that bosh delete-env's CPI uses, from the
// properties of cloud_provider in the rescued manifest, with each value that
// is a whole variable read from the rescued vars. It stays in memory. When
// there is none, it says why, and holds no value of either file.
func (x *teardownRun) rescuedPVEConn() (pvepool.Conn, string) {
	none := "the rescued manifest and vars in " + x.rescue.Dir + " give no Proxmox VE connection"

	var (
		manifest struct {
			CloudProvider struct {
				Properties struct {
					PVE map[string]any `yaml:"pve"`
				} `yaml:"properties"`
			} `yaml:"cloud_provider"`
		}
		vars map[string]any
	)

	m, ok := x.rescuedFile(x.mgmt + ".yml")
	if !ok || yaml.Unmarshal(m, &manifest) != nil {
		return pvepool.Conn{}, none
	}

	if v, held := x.rescuedFile(x.mgmt + ".vars"); held && yaml.Unmarshal(v, &vars) != nil {
		return pvepool.Conn{}, none
	}

	props := map[string]any{}

	for _, key := range pveProps {
		value, set := manifest.CloudProvider.Properties.PVE[key]
		if !set {
			continue
		}

		value, ok = resolveVar(value, vars)
		if !ok {
			return pvepool.Conn{}, pveUnusable(key)
		}

		props[key] = value
	}

	// The CPI's property is user, which pvepool calls username.
	props["username"] = props["user"]

	host, _ := props["host"].(string)
	if host == "" {
		return pvepool.Conn{}, pveUnusable("host")
	}

	port, ok := propInt(props, "port", 8006)
	if !ok {
		return pvepool.Conn{}, pveUnusable("port")
	}

	// The CPI's own default, in jobs/pve_cpi/spec of its release.
	verify, ok := propBool(props, "verify_ssl", true)
	if !ok {
		return pvepool.Conn{}, pveUnusable("verify_ssl")
	}

	conn, ok := pvepool.ConnFromCPI(props, host, port, verify)
	if !ok {
		return pvepool.Conn{}, none
	}

	return conn, ""
}

// pveUnusable says that the property key gives nothing to connect with, and
// never what it holds.
func pveUnusable(key string) string {
	return "cloud_provider.properties.pve." + key + " has no usable value in the rescued manifest and vars"
}

// resolveVar is v, or the value in vars of the variable that v wholly is. It
// fails for a text that holds a variable in any other way, for a name that
// vars doesn't hold, and for a value of vars that holds a variable itself.
func resolveVar(v any, vars map[string]any) (any, bool) {
	s, isText := v.(string)
	if !isText || !strings.Contains(s, "((") {
		return v, true
	}

	ref := wholeVar.FindStringSubmatch(s)
	if ref == nil {
		return nil, false
	}

	value, held := vars[ref[1]]
	if text, isText := value.(string); isText && strings.Contains(text, "((") {
		return nil, false
	}

	return value, held
}

// propInt reads a CPI property that is a number or its text, or def when
// the manifest leaves it out.
func propInt(props map[string]any, key string, def int) (int, bool) {
	v, set := props[key]
	if !set {
		return def, true
	}

	n, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(v)))

	return n, err == nil
}

// propBool reads a CPI property that is a boolean or its text, or def when
// the manifest leaves it out.
func propBool(props map[string]any, key string, def bool) (bool, bool) {
	v, set := props[key]
	if !set {
		return def, true
	}

	b, err := strconv.ParseBool(strings.TrimSpace(fmt.Sprint(v)))

	return b, err == nil
}
