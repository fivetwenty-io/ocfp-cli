// Package leftover finds what a deleted create-env director left on
// Proxmox VE. It reads the director's rescued create-env state, which names
// the director's VM and its disks as the CPI recorded them, and then asks
// the Proxmox VE API which of those, or of anything else that carries the
// director's identity, still exists. It only reads, and it deletes nothing.
package leftover

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// The prefixes of the CPI's disk CIDs. A pvd- CID is base64url of a JSON
// envelope, and a pvz- CID is base64url of the same envelope gzipped.
const (
	diskCIDPlain      = "pvd-"
	diskCIDCompressed = "pvz-"
)

// maxEnvelopeBytes caps a decompressed pvz- envelope. Real ones are a few
// hundred bytes.
const maxEnvelopeBytes = 64 << 10

// stampLen is the length of each part of a stamped VM CID.
const stampLen = 8

var (
	// ErrStateInvalid is a create-env state that does not parse, or that
	// holds a VM, disk, or stemcell CID the CPI could not have written.
	ErrStateInvalid = errors.New("the rescued create-env state is not valid")

	// ErrStateEmpty is a create-env state that names no VM and no disk, so
	// it cannot say what to look for.
	ErrStateEmpty = errors.New("the rescued create-env state names no VM and no disk")
)

// Disk is one persistent disk the state names.
type Disk struct {
	// Volid is the volume the CPI created the disk as. Proxmox VE renames
	// a volume when it moves to another guest, so this is where the disk
	// was born, and not always where it is now.
	Volid string

	// Serial is the disk's stable ID, which the CPI writes as the drive's
	// serial and which survives a rename. It is empty on older disks.
	Serial string
}

// Identity is what marks a resource on Proxmox VE as the director's.
type Identity struct {
	// VMID is the director VM's ID as the state records it, or 0.
	VMID int

	// VMToken is the per-VM token of a stamped VM CID, which the CPI also
	// writes as the VM's bosh-cid-- tag. It is empty for an unstamped CID.
	VMToken string

	// DirectorID is the create-env director ID, which the CPI writes as
	// each VM's bosh-owner-- tag.
	DirectorID string

	// Deployment is the manifest's name, which the CPI writes into each
	// VM's description as its deployment. It is empty when unknown.
	Deployment string

	// Disks are the persistent disks the state names.
	Disks []Disk

	// Stemcells are the volumes of the stemcells the state names.
	Stemcells []string
}

// createEnvState is the part of a bosh create-env state file the check
// reads.
type createEnvState struct {
	DirectorID string `json:"director_id"`
	VM         string `json:"current_vm_cid"`
	Disks      []struct {
		CID string `json:"cid"`
	} `json:"disks"`
	Stemcells []struct {
		CID string `json:"cid"`
	} `json:"stemcells"`
}

// ParseState reads the identity of the director from its create-env state.
func ParseState(raw []byte) (Identity, error) {
	var st createEnvState

	err := json.Unmarshal(raw, &st)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: it does not parse as JSON", ErrStateInvalid)
	}

	id := Identity{DirectorID: strings.ToLower(strings.TrimSpace(st.DirectorID))}

	if cid := strings.TrimSpace(st.VM); cid != "" {
		id.VMID, id.VMToken, err = parseVMCID(cid)
		if err != nil {
			return Identity{}, err
		}
	}

	for _, d := range st.Disks {
		cid := strings.TrimSpace(d.CID)
		if cid == "" {
			continue
		}

		disk, derr := parseDiskCID(cid)
		if derr != nil {
			return Identity{}, derr
		}

		id.Disks = append(id.Disks, disk)
	}

	for _, s := range st.Stemcells {
		cid := strings.TrimSpace(s.CID)
		if cid == "" {
			continue
		}

		volid, serr := parseStemcellCID(cid)
		if serr != nil {
			return Identity{}, serr
		}

		id.Stemcells = append(id.Stemcells, volid)
	}

	if id.VMID == 0 && len(id.Disks) == 0 {
		return Identity{}, ErrStateEmpty
	}

	return id, nil
}

// ManifestName returns the top-level name of a deployment manifest, or ""
// when it has none. Nothing else in the manifest is read.
func ManifestName(raw []byte) string {
	var m struct {
		Name string `yaml:"name"`
	}

	err := yaml.Unmarshal(raw, &m)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(m.Name)
}

// ParseVMCID reads a VM CID, as a director or a create-env state records it,
// into its VMID and its token. The token is empty for a CID that is a VMID
// alone.
func ParseVMCID(cid string) (int, string, error) { return parseVMCID(cid) }

// parseVMCID reads a VM CID, which is a VMID or <vmid>-<cluster>-<token>.
func parseVMCID(cid string) (int, string, error) {
	invalid := fmt.Errorf("%w: its VM CID is neither a VMID nor <vmid>-<cluster>-<token>", ErrStateInvalid)

	parts := strings.Split(cid, "-")
	if len(parts) != 1 && len(parts) != 3 {
		return 0, "", invalid
	}

	vmid, err := strconv.Atoi(parts[0])
	if err != nil || vmid <= 0 || parts[0] != strconv.Itoa(vmid) {
		return 0, "", invalid
	}

	if len(parts) == 1 {
		return vmid, "", nil
	}

	if !isStamp(parts[1]) || !isStamp(parts[2]) {
		return 0, "", invalid
	}

	return vmid, parts[2], nil
}

// isStamp reports whether s is eight lowercase hex characters.
func isStamp(s string) bool {
	if len(s) != stampLen {
		return false
	}

	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

// diskEnvelope is the JSON inside a disk CID.
type diskEnvelope struct {
	V string `json:"v"`
	M *struct {
		ID string `json:"id"`
	} `json:"m"`
}

// parseDiskCID decodes a pvd- or pvz- disk CID into its volume and stable
// ID.
func parseDiskCID(cid string) (Disk, error) {
	invalid := fmt.Errorf("%w: a disk CID is not a pvd- or pvz- envelope the CPI writes", ErrStateInvalid)

	var payload []byte

	switch {
	case strings.HasPrefix(cid, diskCIDPlain):
		raw, err := base64.RawURLEncoding.DecodeString(cid[len(diskCIDPlain):])
		if err != nil {
			return Disk{}, invalid
		}

		payload = raw
	case strings.HasPrefix(cid, diskCIDCompressed):
		raw, err := base64.RawURLEncoding.DecodeString(cid[len(diskCIDCompressed):])
		if err != nil {
			return Disk{}, invalid
		}

		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return Disk{}, invalid
		}

		payload, err = io.ReadAll(io.LimitReader(gz, maxEnvelopeBytes+1))

		_ = gz.Close()

		if err != nil || len(payload) > maxEnvelopeBytes {
			return Disk{}, invalid
		}
	default:
		return Disk{}, invalid
	}

	var env diskEnvelope

	err := json.Unmarshal(payload, &env)
	if err != nil || !strings.Contains(env.V, ":") {
		return Disk{}, invalid
	}

	disk := Disk{Volid: env.V}
	if env.M != nil {
		disk.Serial = env.M.ID
	}

	return disk, nil
}

// parseStemcellCID reads a stemcell CID, ":light:" or ":heavy:" followed by
// the volume of the stemcell's import file.
func parseStemcellCID(cid string) (string, error) {
	for _, prefix := range []string{":light:", ":heavy:"} {
		if volid, ok := strings.CutPrefix(cid, prefix); ok && strings.Contains(volid, ":") {
			return volid, nil
		}
	}

	return "", fmt.Errorf("%w: a stemcell CID is not a :light: or :heavy: CID the CPI writes", ErrStateInvalid)
}
