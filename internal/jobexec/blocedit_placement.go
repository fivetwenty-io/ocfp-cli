package jobexec

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// The sections that have rules of their own.
const (
	sectionProvider    = "provider"
	sectionDeployments = "deployments"
	sectionBastion     = "bastion"
)

// The fields of the VMID range, which set-access changes as one, because a
// change of one end alone can pass through a range that is refused.
const (
	fieldVMIDRange = "vmid_range"
	fieldVMIDStart = "vmid_range_start"
	fieldVMIDEnd   = "vmid_range_end"
)

// The VMIDs that Proxmox takes.
const (
	minVMID = 100
	maxVMID = 999999999
)

var (
	errNotFlavor = errors.New("is not one of the Proxmox flavors")
	errNoMode    = errors.New("cannot be cleared; name dev or release")
)

// placementFields is every field of the provider section that says where the
// bloc's machines go on a shared Proxmox. Only bloc-config.set-access edits
// one, a field at a time.
//
//nolint:gochecknoglobals // a constant table
var placementFields = map[string]editKind{
	"nodes":             editList,
	"pin_az_nodes":      editFlag,
	"vm_storage":        editText,
	"disk_storage":      editText,
	"disk_storage_type": editText,
	"stemcell_storage":  editText,
	"iso_storage":       editText,
	"template_bridge":   editText,
	fieldVMIDRange:      editNumber,
}

func checkFlavor(v string) error {
	if !slices.Contains(pve.FlavorNames(), v) {
		return fmt.Errorf("%w, which are %s", errNotFlavor, strings.Join(pve.FlavorNames(), ", "))
	}

	return nil
}

// fieldOf is the value of the field key of s, or "".
func fieldOf(s BlocSection, key string) string {
	for _, f := range s.Fields {
		if f.Key == key {
			return f.Value
		}
	}

	return ""
}

// placementNow is the value of the placement field name as s shows it, in the
// form that the request's before and after have.
func placementNow(s BlocSection, name string) []string {
	switch name {
	case "nodes":
		return listOf(s, name)
	case fieldVMIDRange:
		start, end := fieldOf(s, fieldVMIDStart), fieldOf(s, fieldVMIDEnd)
		if start == "" && end == "" {
			return []string{}
		}

		if start == "" {
			start = noRanges
		}

		if end == "" {
			end = noRanges
		}

		return []string{start + "-" + end}
	default:
		if v := fieldOf(s, name); v != "" {
			return []string{v}
		}

		return []string{}
	}
}

// readPlacement reads the request of bloc-config.set-access for a field of
// the provider section.
func (x *blocConfigRun) readPlacement(name string) error {
	kind, ok := placementFields[name]
	if !ok {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigFieldRefused, "the field %s of the provider section cannot be edited; the fields that can are %s", quote(name), strings.Join(slices.Sorted(maps.Keys(placementFields)), ", "))
	}

	err := x.readBeforeAfter()
	if err != nil {
		return err
	}

	invalid := func(why string) error {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "%s %s", name, why)
	}

	x.now = func(s BlocSection) []string { return placementNow(s, name) }
	x.shows = func(s BlocSection) bool { return slices.Equal(x.now(s), x.after) }
	x.check = func(_ []byte, was BlocDefinition) error { return onProxmox(x.bloc, was) }
	path := []string{name}

	switch {
	case name == fieldVMIDRange:
		return x.readRange()
	case kind == editList:
		if len(x.after) == 0 {
			return invalid("cannot be emptied, because no availability zone could be made")
		}

		err = editField{path: path, kind: kind, check: checkName}.checkList(x.after)
		if err != nil {
			return invalid(err.Error())
		}

		x.edits = []config.BlocEdit{{Path: path, Value: x.after, Remove: false}}
	case len(x.after) > 1:
		return invalid(errNotOne.Error())
	case kind == editFlag:
		if len(x.after) != 1 || (x.after[0] != "true" && x.after[0] != "false") {
			return invalid(errNotFlag.Error())
		}

		x.edits = []config.BlocEdit{{Path: path, Value: x.after[0] == "true", Remove: false}}
	case len(x.after) == 0:
		x.edits = []config.BlocEdit{{Path: path, Value: nil, Remove: true}}
	default:
		err = checkName(x.after[0])
		if err != nil {
			return invalid(err.Error())
		}

		x.edits = []config.BlocEdit{{Path: path, Value: x.after[0], Remove: false}}
	}

	return nil
}

// readRange reads the new VMID range, start-end, and checks it against the
// other blocs of the file when the file is read.
func (x *blocConfigRun) readRange() error {
	invalid := mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid,
		"vmid_range is start-end, two whole numbers from %d to %d with the start below the end", minVMID, maxVMID)

	if len(x.after) != 1 {
		return invalid
	}

	a, b, ok := strings.Cut(x.after[0], "-")
	start, errA := strconv.Atoi(a)
	end, errB := strconv.Atoi(b)

	if !ok || errA != nil || errB != nil || strconv.Itoa(start) != a || strconv.Itoa(end) != b ||
		start < minVMID || end > maxVMID || start >= end {
		return invalid
	}

	x.edits = []config.BlocEdit{
		{Path: []string{fieldVMIDStart}, Value: start, Remove: false},
		{Path: []string{fieldVMIDEnd}, Value: end, Remove: false},
	}
	x.check = func(held []byte, was BlocDefinition) error {
		err := onProxmox(x.bloc, was)
		if err != nil {
			return err
		}

		return x.overlaps(held, start, end)
	}

	return nil
}

// endpointHost is the host of a Proxmox API endpoint, or "".
func endpointHost(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}

	return strings.ToLower(u.Hostname())
}

// placedBloc is what a bloc's entry says of where its VMIDs are. The entry is
// read as it is written, because a bloc whose credentials are elsewhere does
// not load and still holds its range.
type placedBloc struct {
	Provider    string `yaml:"provider"`
	APIEndpoint string `yaml:"api_endpoint"`
	Start       int    `yaml:"vmid_range_start"`
	End         int    `yaml:"vmid_range_end"`
}

// vmids is the range the bloc uses, with ocfp's default for an end it does
// not set, and how to say that it uses it.
func (p placedBloc) vmids() (int, int, string) {
	from, to, how := p.Start, p.End, "uses"
	if from <= 0 {
		from = config.PVEVMIDDefaultStart
	}

	if to <= 0 {
		to = config.PVEVMIDDefaultEnd
	}

	if p.Start <= 0 && p.End <= 0 {
		how = "sets no range and so uses"
	}

	return from, to, how
}

// overlaps refuses a VMID range that runs into the range of another bloc of
// the config file on the same Proxmox. A bloc that sets no range uses ocfp's
// default one. A bloc whose api_endpoint names another host may be another
// node of the same cluster, or another cluster, so it is not refused and its
// name goes into x.notChecked.
func (x *blocConfigRun) overlaps(held []byte, start, end int) error {
	var doc struct {
		Blocs map[string]any `yaml:"blocs"`
	}

	unchecked := func(name string) error {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "the range cannot be checked against bloc %s, whose entry cannot be read", name)
	}

	if yaml.Unmarshal(held, &doc) != nil {
		return unchecked(x.bloc)
	}

	entry := func(name string) (placedBloc, error) {
		var p placedBloc

		b, err := yaml.Marshal(doc.Blocs[name])
		if err == nil {
			err = yaml.Unmarshal(b, &p)
		}

		if err != nil {
			return p, unchecked(quote(name))
		}

		return p, nil
	}

	own, err := entry(x.bloc)
	if err != nil {
		return err
	}

	host := endpointHost(own.APIEndpoint)
	x.notChecked = nil

	for _, name := range slices.Sorted(maps.Keys(doc.Blocs)) {
		if name == x.bloc {
			continue
		}

		other, err := entry(name)
		if err != nil {
			return err
		}

		if !strings.EqualFold(other.Provider, "pve") {
			continue
		}

		theirs := endpointHost(other.APIEndpoint)

		from, to, how := other.vmids()

		switch {
		case start > to || from > end:
		case host != "" && theirs != "" && host != theirs:
			x.notChecked = append(x.notChecked, name)
		default:
			return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "the range %d-%d overlaps bloc %s, which %s %d-%d", start, end, quote(name), how, from, to)
		}
	}

	return nil
}

// onProxmox refuses an edit of a section that only a Proxmox bloc takes.
func onProxmox(bloc string, was BlocDefinition) error {
	s, _ := sectionOf(was, sectionProvider)
	if !strings.EqualFold(fieldOf(s, "provider"), "pve") {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigFieldRefused, "bloc %s is not on Proxmox, so this field is changed on the bastion", bloc)
	}

	return nil
}

// checkModes refuses a change of modes that the next bastion init or deploy
// would fail on.
func (x *blocConfigRun) checkModes(was BlocDefinition) error {
	s, _ := sectionOf(was, sectionDeployments)

	known := append([]string{"bosh", "cf"}, blocenv.ServiceRepos()...)

	for _, entry := range listOf(s, "entries") {
		name, _, _ := strings.Cut(entry, "=")

		known = append(known, name)
	}

	for _, e := range x.edits {
		name := e.Path[1]

		if name == "url" || !slices.Contains(known, name) {
			return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "%s is not a deployment of bloc %s", quote(name), x.bloc)
		}

		if e.Value == config.DeploymentModeRelease && fieldOf(s, "url") == "" {
			return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "release mode needs deployments.url, which bloc %s does not set", x.bloc)
		}

		err := x.envFilesUnedited(name)
		if err != nil {
			return err
		}
	}

	return nil
}

// maxMarkedEnvFile bounds an env file that is checked for hand edits.
const maxMarkedEnvFile = 1 << 20

// envFilesUnedited refuses when an env file of the bloc in the deployment's
// repository was edited by hand, because the next deploy would not write the
// new kit name over it.
func (x *blocConfigRun) envFilesUnedited(deployment string) error {
	dir := filepath.Join(x.s.deployments, deployment)

	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	unread := func(name string) error {
		return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid, "%s/%s cannot be read, so it cannot be checked for hand edits", deployment, quote(name))
	}

	if err != nil {
		return unread(".")
	}

	for _, e := range entries {
		name := e.Name()
		if name != x.bloc+".yml" && (!strings.HasPrefix(name, x.bloc+"-") || !strings.HasSuffix(name, ".yml")) {
			continue
		}

		if !e.Type().IsRegular() {
			return unread(name)
		}

		f, err := os.Open(filepath.Join(dir, name)) //nolint:gosec // a listed file of the deployment repository
		if err != nil {
			return unread(name)
		}

		data, err := io.ReadAll(io.LimitReader(f, maxMarkedEnvFile))
		_ = f.Close()

		if err != nil {
			return unread(name)
		}

		if mgmtenv.Check(name, data) != nil {
			return mgmtenv.Refuse(blocenv.CodeBlocConfigInvalid,
				"the env file %s/%s was written or edited by hand, so a deploy would not take the new mode; change it on the bastion", deployment, name)
		}
	}

	return nil
}
