package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocmark"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/recycle"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// recycleJournalResourceType is the state resource type holding a recycle's
// progress. It lives in the bloc's own state file so an operator who has the
// state file has the recovery map.
const recycleJournalResourceType = "recycle_journal"

// replacementSuffix is appended to a VM's name while its replacement is being
// built.
//
// The transient name is not cosmetic. Bastion discovery matches on name, and
// teardown deliberately refuses to act when several guests share one, so two
// live guests carrying the final name would break both for as long as the
// window lasted.
const replacementSuffix = "-next"

// Errors returned by the recycle adapter.
var (
	ErrRecycleNoBastion      = errors.New("no bastion recorded for this bloc; nothing to recycle")
	ErrRecycleNoDataVolume   = errors.New("no preserved data volume recorded; the disk to carry across is unknown")
	ErrRecycleOtherNode      = errors.New("the data disk can't be handed to a VM on another node, so this run changed nothing")
	ErrRecycleNodeOffline    = errors.New("a node of the cluster is offline, so a VM that isn't seen can still exist")
	ErrRecycleDiskUnknown    = errors.New("it isn't known where the data disk is")
	ErrRecycleOwnerUntold    = errors.New("the provider doesn't tell which VM has a disk")
	ErrRecycleVMLocked       = errors.New("a VM of the recycle is locked, so this run stopped")
	ErrRecycleDeleteRefused  = errors.New("refusing to delete a VM, because its delete could take the data disk with it")
	ErrRecycleAmbiguousGuest = errors.New("more than one guest has the name; remove or rename all but one")
	ErrRecycleImageMissing   = errors.New(
		"the configured image is not present on the cluster. Build it first with `ocfp pve template provision <name>`")
	ErrArchiveUnsupported = errors.New(
		"this provider cannot take an archive from the CLI; take one yourself before continuing")
)

// Archiver is the optional capability of taking a backup that survives the VM
// being destroyed.
//
// It is optional because a snapshot is universal and an archive is not: on
// Proxmox it is a vzdump to a backup-capable storage, which has no equivalent
// on every provider. A provider that cannot do it says so rather than
// pretending the safety copy exists.
type Archiver interface {
	ArchiveInstance(ctx context.Context, instanceID, storage string) error
}

// BastionRecycleCluster adapts the bootstrap manager to recycle.Cluster.
//
// It lives here rather than in the recycle package so it can reuse the bastion
// build path that already knows how to resolve the image, the flavor, the
// subnet, the static address, and the SMBIOS payload. Duplicating that in a
// second place is how the replacement quietly stops matching what a fresh
// bootstrap produces.
type BastionRecycleCluster struct {
	mgr *Manager

	// archiveStorage names the backup storage for the safety copy.
	archiveStorage string

	// safetyCopyTaken records that the operator already has a copy, for the
	// case where they took one by hand.
	safetyCopyTaken bool

	// out takes the lines that tell the operator what happens.
	out io.Writer
}

// NewBastionRecycleCluster returns a recycle.Cluster for this bloc's bastion.
func NewBastionRecycleCluster(mgr *Manager, archiveStorage string) *BastionRecycleCluster {
	return &BastionRecycleCluster{mgr: mgr, archiveStorage: archiveStorage, out: os.Stdout}
}

// WithSafetyCopyTaken records that the operator already holds a copy of the OS
// disk, so the recycle need not take one.
func (c *BastionRecycleCluster) WithSafetyCopyTaken(taken bool) *BastionRecycleCluster {
	c.safetyCopyTaken = taken

	return c
}

// WithOutput sends the lines for the operator to w, and not to the standard
// output.
func (c *BastionRecycleCluster) WithOutput(w io.Writer) *BastionRecycleCluster {
	c.out = w

	return c
}

func (c *BastionRecycleCluster) finalName() string {
	return c.mgr.options.BlocName + "-bastion"
}

func (c *BastionRecycleCluster) transientName() string {
	return c.finalName() + replacementSuffix
}

// expect returns a context that says which VM the calls made with it mean by
// id. The original and the replacement differ in their names, and either can
// be on another node than the configured one. An empty id is no VM.
func (c *BastionRecycleCluster) expect(ctx context.Context, id, name string) context.Context {
	if id == "" {
		return ctx
	}

	return cpi.ExpectGuestByID(ctx, id, cpi.ExpectedGuest{Name: name, Bloc: c.mgr.options.BlocName})
}

// listInstances lists the guests for a decision about one that may be absent,
// with the nodes that are offline. A provider's plain listing can leave out
// the part that didn't answer, so a provider that can say so is asked for a
// complete one.
func (c *BastionRecycleCluster) listInstances(ctx context.Context) ([]*cpi.Instance, []string, error) {
	compute := c.mgr.provider.ComputeManager()

	lister, ok := compute.(interface {
		ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error)
	})
	if ok {
		return lister.ListEveryInstanceAndOffline(ctx, nil)
	}

	instances, err := compute.ListInstances(ctx, nil)

	return instances, nil, err
}

// findByName returns the VMID of the guest with the given name, if one exists.
// A guest tagged for another bloc is not it, and two guests are an error. A
// listing that failed is an error, because a guest that nobody could see is
// not one that is missing. So is a guest that isn't listed while a node is
// offline, because it can be on that node.
func (c *BastionRecycleCluster) findByName(ctx context.Context, name string) (string, bool, error) {
	instances, offline, err := c.listInstances(ctx)
	if err != nil {
		return "", false, fmt.Errorf("list instances to find the guest %s: %w", name, err)
	}

	var ids []string

	for _, inst := range instances {
		if inst != nil && inst.Name == name && !blocmark.TaggedForAnother(inst, c.mgr.options.BlocName) {
			ids = append(ids, inst.ID)
		}
	}

	switch {
	case len(ids) == 1:
		return ids[0], true, nil
	case len(ids) > 1:
		return "", false, fmt.Errorf("%w: %s (%s)", ErrRecycleAmbiguousGuest, name, strings.Join(ids, ", "))
	}

	if len(offline) > 0 {
		return "", false, fmt.Errorf("%w: %s isn't on a node that answers, and it can be on %s, which is offline. Run this again when every node is online",
			ErrRecycleNodeOffline, name, strings.Join(offline, ", "))
	}

	return "", false, nil
}

// tellsDiskOwner reports whether the provider says which VM has a volume.
// STACKIT doesn't, so nothing there can show that the data disk is safe.
func (c *BastionRecycleCluster) tellsDiskOwner() bool {
	return !strings.EqualFold(c.mgr.options.Provider, "stackit")
}

// dataVolumeID returns the volume this recycle carries across.
func (c *BastionRecycleCluster) dataVolumeID() (string, error) {
	res, _ := c.mgr.stateManager.GetResource(state.ResourceTypeVolume, c.mgr.bastionDataVolumeName())
	if res == nil || res.ID == "" {
		return "", ErrRecycleNoDataVolume
	}

	return res.ID, nil
}

// Observe reports the three facts that place an interrupted run. It fails when
// one of them can't be read, and when the disk could never be handed over, so
// that a run stops before it changes anything.
func (c *BastionRecycleCluster) Observe(ctx context.Context) (recycle.Observation, error) {
	if p := strings.ToLower(c.mgr.options.Provider); p == "aws" || p == "gcp" {
		return recycle.Observation{}, fmt.Errorf("bastion recycle on %s requires cloud-native staged replacement; the PVE stopped-create sequence is unsupported (original left untouched)", p)
	}

	originalID, originalExists, err := c.findByName(ctx, c.finalName())
	if err != nil {
		return recycle.Observation{}, err
	}

	replacementID, replacementExists, err := c.findByName(ctx, c.transientName())
	if err != nil {
		return recycle.Observation{}, err
	}

	if !c.tellsDiskOwner() {
		left := ""
		if replacementExists {
			left = fmt.Sprintf(". %s was left in place", recycleGuest{id: replacementID, name: c.transientName()})
		}

		return recycle.Observation{}, fmt.Errorf("%w on %s, so nothing shows that the data disk is safe, and this run changed nothing%s",
			ErrRecycleOwnerUntold, c.mgr.options.Provider, left)
	}

	obs := recycle.Observation{
		OriginalExists:    originalExists,
		ReplacementExists: replacementExists,
		DiskOwner:         recycle.DiskOrphaned,
	}

	ctx = c.expect(ctx, originalID, c.finalName())
	ctx = c.expect(ctx, replacementID, c.transientName())

	err = c.checkLocks(ctx, recycleGuest{id: originalID, name: c.finalName()}, recycleGuest{id: replacementID, name: c.transientName()})
	if err != nil {
		return recycle.Observation{}, err
	}

	_, owned, err := c.dataVolumeOwnedBy(ctx, replacementID)
	if err != nil {
		return recycle.Observation{}, err
	}

	if owned {
		obs.DiskOwner = recycle.DiskOnReplacement

		return obs, nil
	}

	_, owned, err = c.dataVolumeOwnedBy(ctx, originalID)
	if err != nil {
		return recycle.Observation{}, err
	}

	if owned {
		obs.DiskOwner = recycle.DiskOnOriginal
	}

	return obs, c.checkOneNode(ctx, originalID, replacementID)
}

// checkLocks refuses when the provider has one of the VMs locked. Another task
// is at work on the VM then, and a stop, a delete, or a handover would get in
// its way. An empty ID is a VM that doesn't exist. A provider that has no such
// lock isn't asked.
func (c *BastionRecycleCluster) checkLocks(ctx context.Context, guests ...recycleGuest) error {
	locks, ok := c.mgr.provider.ComputeManager().(interface {
		InstanceLock(ctx context.Context, instanceID string) (string, error)
	})
	if !ok {
		return nil
	}

	for _, guest := range guests {
		if guest.id == "" {
			continue
		}

		lock, err := locks.InstanceLock(ctx, guest.id)
		if err != nil {
			return fmt.Errorf("read the lock of %s: %w", guest, err)
		}

		if lock != "" {
			return fmt.Errorf("%w: %s has the lock %q. Wait until the task that set it has ended, and run this again",
				ErrRecycleVMLocked, guest, lock)
		}
	}

	return nil
}

// checkOneNode refuses when the disk would have to go from the original to a
// VM on another node, which Proxmox VE can't do. A replacement that doesn't
// exist yet is going to be on the configured node. An empty ID is a VM that
// doesn't exist.
func (c *BastionRecycleCluster) checkOneNode(ctx context.Context, originalID, replacementID string) error {
	if originalID == "" || !strings.EqualFold(c.mgr.options.Provider, "pve") {
		return nil
	}

	from, err := c.nodeOf(ctx, originalID)
	if err != nil {
		return err
	}

	if replacementID == "" {
		if to := c.mgr.options.Region; to != "" && from != to {
			return fmt.Errorf("%w: VM %s is on node %s, and its replacement would be made on node %s. Move the VM back, or set region to %s in the bloc's config, and run the recycle again",
				ErrRecycleOtherNode, originalID, from, to, from)
		}

		return nil
	}

	to, err := c.nodeOf(ctx, replacementID)
	if err != nil {
		return err
	}

	if from != to {
		return fmt.Errorf("%w: the original is VM %s on node %s, and the replacement is VM %s on node %s. Move one of them to the node of the other, and run the recycle again",
			ErrRecycleOtherNode, originalID, from, replacementID, to)
	}

	return nil
}

// nodeOf returns the node that a VM is on.
func (c *BastionRecycleCluster) nodeOf(ctx context.Context, instanceID string) (string, error) {
	inst, err := c.mgr.provider.ComputeManager().GetInstance(ctx, instanceID)
	if err != nil {
		return "", fmt.Errorf("read the node of VM %s: %w", instanceID, err)
	}

	return inst.AvailabilityZone, nil
}

// dataVolumeOwnedBy returns the data volume currently owned by the given
// instance, if any. A read that failed is an error and never a missing disk.
//
// Ownership is resolved from the provider rather than from the recorded volume
// id, because a Proxmox reassignment RENAMES the volume to match its new
// owner: vm-100-data becomes vm-137-data. Tracking the disk by its id across a
// handover would therefore lose it exactly when it matters most. The
// authoritative link is the owner the provider reports on each volume.
func (c *BastionRecycleCluster) dataVolumeOwnedBy(ctx context.Context, instanceID string) (string, bool, error) {
	if instanceID == "" {
		return "", false, nil
	}

	vols, err := c.mgr.provider.StorageManager().ListVolumes(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("list the volumes to find the data disk of VM %s: %w", instanceID, err)
	}

	// The serial is asked for first, because it is the only identity that
	// survives a handover. Proxmox renames a reassigned volume to match its
	// new owner, so vm-100-data arrives as vm-102-disk-1 and no name-based
	// rule can tell it from the OS disk beside it.
	bySerial, ok := c.mgr.provider.StorageManager().(interface {
		VolumeBySerial(ctx context.Context, instanceID, serial string) (string, bool, error)
	})
	if ok {
		volID, found, err := bySerial.VolumeBySerial(ctx, instanceID, config.BastionDataDiskSerial)
		if err != nil {
			return "", false, fmt.Errorf("read the disks of VM %s to find the data disk: %w", instanceID, err)
		}

		if found {
			return volID, true, nil
		}
	}

	// The recorded id is consulted next because a handover renames the disk.
	// Ask for it rather than requiring it: a bloc whose disk has never been
	// recorded still has to be recognizable.
	recorded, _ := c.dataVolumeID()

	for _, v := range vols {
		if v.AttachedTo != instanceID {
			continue
		}

		if isPreservedDataVolume(v, recorded) {
			return v.ID, true, nil
		}
	}

	return "", false, nil
}

// isPreservedDataVolume reports whether a provider volume is the disk this
// recycle carries across.
//
// The disk starts life named after the bloc, so a "-data" suffix finds it.
// Proxmox's move_disk then renames it after its new owner, and the disk
// becomes "vm-102-disk-1": no suffix, and nothing about the name says what it
// is any more. That broke both halves of a resumed run, because Observe could
// no longer see who held the disk and the handover fell back to a recorded id
// naming a volume that no longer existed.
//
// So the recorded id decides when we have one, and the suffix stays as the
// fallback for a disk this bloc has not recorded yet.
func isPreservedDataVolume(vol *cpi.Volume, recordedID string) bool {
	if vol == nil {
		return false
	}

	if recordedID != "" {
		return vol.ID == recordedID || vol.Name == recordedID
	}

	return strings.HasSuffix(vol.Name, "-data") || strings.HasSuffix(vol.ID, "-data")
}

// checkSafetyCopy refuses a recycle that has no safety copy and no way to take
// one.
func (c *BastionRecycleCluster) checkSafetyCopy() error {
	err := checkSafetyCopyPlan(c.archiveStorage, c.safetyCopyTaken)
	if err != nil || c.archiveStorage == "" {
		return err
	}

	if _, ok := c.mgr.provider.ComputeManager().(Archiver); !ok {
		return ErrArchiveUnsupported
	}

	return nil
}

// StopOriginal stops the VM being replaced. Proxmox requires this before a
// disk can be reassigned out of it. A recycle that couldn't take its safety
// copy ends here, while the VM still runs.
func (c *BastionRecycleCluster) StopOriginal(ctx context.Context) error {
	if err := c.checkSafetyCopy(); err != nil {
		return err
	}

	id, ok, err := c.findByName(ctx, c.finalName())
	if err != nil {
		return err
	}

	if !ok {
		return ErrRecycleNoBastion
	}

	replacementID, _, err := c.findByName(ctx, c.transientName())
	if err != nil {
		return err
	}

	ctx = c.expect(ctx, id, c.finalName())
	ctx = c.expect(ctx, replacementID, c.transientName())

	err = c.checkLocks(ctx, recycleGuest{id: id, name: c.finalName()}, recycleGuest{id: replacementID, name: c.transientName()})
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(c.out, "    • Stopping %s (%s)\n", c.finalName(), id)

	return c.mgr.provider.ComputeManager().StopInstance(ctx, id)
}

// StartOriginal restarts the VM the quiesce stopped. This is a compensation,
// run only on abort.
func (c *BastionRecycleCluster) StartOriginal(ctx context.Context) error {
	id, ok, err := c.findByName(ctx, c.finalName())
	if err != nil || !ok {
		return err
	}

	ctx = c.expect(ctx, id, c.finalName())

	err = c.checkLocks(ctx, recycleGuest{id: id, name: c.finalName()})
	if err != nil {
		return err
	}

	return c.mgr.provider.ComputeManager().StartInstance(ctx, id)
}

// Snapshot takes the recycle's safety copy.
//
// It deliberately does NOT take a VM snapshot, despite the name the engine
// gives the phase. A snapshot pins every disk in the VM's config, and Proxmox
// then refuses to move or detach any of them, so snapshotting here would
// deadlock the handover two phases later. recycleSafetyCopyRationale explains
// it at length, and a test pins the reasoning.
//
// The copy that works is a vzdump archive: it pins nothing, it survives the VM
// being destroyed, and with the data disk marked backup=0 it captures exactly
// the half that is about to be thrown away.
func (c *BastionRecycleCluster) Snapshot(ctx context.Context) error {
	err := c.checkSafetyCopy()
	if err != nil {
		return err
	}

	if c.archiveStorage == "" {
		_, _ = fmt.Fprintln(c.out,
			"    • Skipping the safety copy; you confirmed one already exists.")

		return nil
	}

	return c.Archive(ctx)
}

// Archive takes a copy that survives the VM being destroyed.
func (c *BastionRecycleCluster) Archive(ctx context.Context) error {
	archiver, ok := c.mgr.provider.ComputeManager().(Archiver)
	if !ok {
		return ErrArchiveUnsupported
	}

	id, found, err := c.findByName(ctx, c.finalName())
	if err != nil {
		return err
	}

	if !found {
		return ErrRecycleNoBastion
	}

	_, _ = fmt.Fprintf(c.out, "    • Archiving %s to %s (this takes a while)\n", c.finalName(), c.archiveStorage)
	_, _ = fmt.Fprintf(c.out, "      The archive holds every disk of %s that isn't marked backup=0, with the secrets on them. Whoever can read the backups on %s can read it.\n",
		c.finalName(), c.archiveStorage)

	err = archiver.ArchiveInstance(c.expect(ctx, id, c.finalName()), id, c.archiveStorage)
	if err != nil {
		return fmt.Errorf("the archive of %s to %s isn't known to be complete, so the run stopped. %s is stopped, and this run deleted no VM and moved no disk. To start %s again, run `ocfp bastion recycle --bloc %s --abort`. One possible cause is that the storage has reached its limit of backups for this VM: %w",
			c.finalName(), c.archiveStorage, c.finalName(), c.finalName(), c.mgr.options.BlocName, err)
	}

	return nil
}

// BuildReplacement creates the replacement under the transient name, stopped.
//
// It goes through the same bastion build path a fresh bootstrap uses, so the
// replacement matches what a new bloc would get rather than drifting from it.
func (c *BastionRecycleCluster) BuildReplacement(ctx context.Context) error {
	_, exists, err := c.findByName(ctx, c.transientName())
	if err != nil {
		return err
	}

	if exists {
		logger.Infof("Replacement %s already exists; not rebuilding", c.transientName())

		return nil
	}

	// Refuse rather than trigger a multi-gigabyte download and a
	// serial-console build with the bastion already stopped.
	if _, err := c.mgr.resolveImageID(ctx, c.mgr.config.Bastion.Image); err != nil {
		return fmt.Errorf("%w: %s", ErrRecycleImageMissing, c.mgr.config.Bastion.Image)
	}

	networkID, subnetInfo, err := c.mgr.resolveBastionNetworking()
	if err != nil {
		return fmt.Errorf("resolve networking: %w", err)
	}

	sgID, err := c.mgr.getBastionSecurityGroup()
	if err != nil {
		return fmt.Errorf("resolve security group: %w", err)
	}

	_, _ = fmt.Fprintf(c.out, "    • Building replacement %s (stopped)\n", c.transientName())

	inst, err := c.mgr.createBastionInstanceStopped(ctx, c.transientName(), networkID, subnetInfo, sgID)
	if err != nil {
		return fmt.Errorf("build replacement: %w", err)
	}

	logger.Infof("Replacement bastion %s created as %s", c.transientName(), inst.ID)

	return nil
}

// DeleteReplacement removes the replacement. This is a compensation. Where the
// provider doesn't tell which VM has the disk, it leaves the replacement and
// says so, and the abort goes on to start the original.
func (c *BastionRecycleCluster) DeleteReplacement(ctx context.Context) error {
	id, ok, err := c.findByName(ctx, c.transientName())
	if err != nil || !ok {
		return err
	}

	replacement := recycleGuest{id: id, name: c.transientName()}

	if !c.tellsDiskOwner() {
		_, _ = fmt.Fprintf(c.out, "    • Leaving %s in place, because %s doesn't tell which VM has a disk. Check that %s has the data disk, and then delete %s yourself\n",
			replacement, c.mgr.options.Provider, c.finalName(), replacement)

		return nil
	}

	return c.deleteWithoutDisk(ctx, replacement, c.finalName())
}

// deleteWithoutDisk deletes a VM of the recycle. The delete takes each disk of
// the VM with it, so this first reads that the VM doesn't have the data disk
// and that the other one does.
func (c *BastionRecycleCluster) deleteWithoutDisk(ctx context.Context, doomed recycleGuest, otherName string) error {
	otherID, ok, err := c.findByName(ctx, otherName)
	if err != nil {
		return err
	}

	if !ok {
		return fmt.Errorf("%w: %s doesn't exist, so nothing shows that the disk is safe, and %s was left in place", ErrRecycleDeleteRefused, otherName, doomed)
	}

	ctx = c.expect(ctx, doomed.id, doomed.name)
	ctx = c.expect(ctx, otherID, otherName)

	volID, holds, err := c.dataVolumeOwnedBy(ctx, doomed.id)
	if err != nil {
		return err
	}

	if holds {
		return fmt.Errorf("%w: %s has the data disk %s", ErrRecycleDeleteRefused, doomed, volID)
	}

	_, holds, err = c.dataVolumeOwnedBy(ctx, otherID)
	if err != nil {
		return err
	}

	if !holds {
		return fmt.Errorf("%w: the data disk isn't on %s, so %s was left in place", ErrRecycleDeleteRefused, recycleGuest{id: otherID, name: otherName}, doomed)
	}

	err = c.checkLocks(ctx, doomed, recycleGuest{id: otherID, name: otherName})
	if err != nil {
		return err
	}

	return c.mgr.provider.ComputeManager().DeleteInstance(ctx, doomed.id)
}

// HandOverDisk moves the data disk from the original to the replacement.
func (c *BastionRecycleCluster) HandOverDisk(ctx context.Context) error {
	return c.moveDisk(ctx, c.finalName(), c.transientName())
}

// ReturnDisk moves the data disk back. This is a compensation.
func (c *BastionRecycleCluster) ReturnDisk(ctx context.Context) error {
	return c.moveDisk(ctx, c.transientName(), c.finalName())
}

// recycleGuest is one of the two VMs of a recycle.
type recycleGuest struct {
	id, name string
}

func (g recycleGuest) String() string {
	return fmt.Sprintf("VM %s (%s)", g.id, g.name)
}

// heldDisk is the data disk and the VM that has it. The zero value is a disk
// that neither VM has.
type heldDisk struct {
	guest    recycleGuest
	volumeID string

	// bare says that only its slot tells the disk. It has no serial, and the
	// state has another name for it.
	bare bool
}

// findDisk reads which of the two VMs has the data disk. It asks both for the
// disk that is known by its serial or its recorded name. When neither has it,
// it looks in the slot that the disk is always put in, because a handover that
// broke off can leave the disk there with a new name and without its serial.
// The replacement is built with that slot empty.
func (c *BastionRecycleCluster) findDisk(ctx context.Context, guests ...recycleGuest) (heldDisk, error) {
	for _, guest := range guests {
		volID, found, err := c.dataVolumeOwnedBy(ctx, guest.id)
		if err != nil {
			return heldDisk{}, err
		}

		if found {
			return heldDisk{guest: guest, volumeID: volID}, nil
		}
	}

	slots, ok := c.mgr.provider.StorageManager().(interface {
		VolumeInSlot(ctx context.Context, instanceID, slot string) (string, bool, error)
	})
	if !ok {
		return heldDisk{}, nil
	}

	var held heldDisk

	for _, guest := range guests {
		volID, found, err := slots.VolumeInSlot(ctx, guest.id, bastionDataSlot)
		if err != nil {
			return heldDisk{}, fmt.Errorf("read slot %s of %s to find the data disk: %w", bastionDataSlot, guest, err)
		}

		if !found {
			continue
		}

		if held.volumeID != "" {
			return heldDisk{}, fmt.Errorf("%w: %s has %s in slot %s, %s has %s there, and neither has the serial of the data disk",
				ErrRecycleDiskUnknown, held.guest, held.volumeID, bastionDataSlot, guest, volID)
		}

		held = heldDisk{guest: guest, volumeID: volID, bare: true}
	}

	return held, nil
}

// keepDisk finishes a handover. The disk is where it belongs, so this puts
// back the serial that the guest finds it by, and records its name and its VM.
func (c *BastionRecycleCluster) keepDisk(ctx context.Context, disk heldDisk) error {
	if disk.bare {
		err := c.mgr.provider.StorageManager().AttachVolume(ctx, disk.volumeID, disk.guest.id, c.mgr.bastionDataDevice())
		if err != nil {
			return fmt.Errorf("%s has the data disk %s now, without the serial that the guest finds it by, so run this again: %w",
				disk.guest, disk.volumeID, err)
		}
	}

	return c.recordVolumeOwner(disk.volumeID, disk.guest.id)
}

// diskReadTimeout bounds the read after a handover that failed. The handover
// may have failed because its own time was up, so the read gets its own.
const diskReadTimeout = 30 * time.Second

// whereDiskIs reads which VM has the data disk after a handover that failed,
// and says so in a sentence for the operator.
func (c *BastionRecycleCluster) whereDiskIs(ctx context.Context, guests ...recycleGuest) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), diskReadTimeout)
	defer cancel()

	disk, err := c.findDisk(ctx, guests...)

	switch {
	case err != nil:
		return fmt.Sprintf("Which VM has the data disk now isn't known: %v", err)
	case disk.volumeID == "":
		return fmt.Sprintf("Neither %s nor %s has the data disk now", guests[0], guests[1])
	default:
		return fmt.Sprintf("The data disk is %s on %s now", disk.volumeID, disk.guest)
	}
}

// volumeReassigner is the optional capability of handing a disk from one VM to
// another without a moment in which neither has it.
type volumeReassigner interface {
	ReassignVolume(ctx context.Context, volumeID, sourceInstanceID, targetInstanceID, targetSlot string) error
}

// moveDisk moves the data volume between two named guests. It does nothing
// when the second one already has the disk, because the journal records a
// phase before it runs, and a resume lands here whether the move finished or
// not.
func (c *BastionRecycleCluster) moveDisk(ctx context.Context, fromName, toName string) error {
	toID, ok, err := c.findByName(ctx, toName)
	if err != nil {
		return err
	}

	if !ok {
		return fmt.Errorf("%w: %s", ErrRecycleNoBastion, toName)
	}

	fromID, ok, err := c.findByName(ctx, fromName)
	if err != nil {
		return err
	}

	if !ok {
		return fmt.Errorf("%w: %s", ErrRecycleNoBastion, fromName)
	}

	from, to := recycleGuest{id: fromID, name: fromName}, recycleGuest{id: toID, name: toName}
	ctx = c.expect(ctx, fromID, fromName)
	ctx = c.expect(ctx, toID, toName)

	disk, err := c.findDisk(ctx, to, from)
	if err != nil {
		return err
	}

	if disk.guest == to {
		_, _ = fmt.Fprintf(c.out, "    • %s already holds %s; nothing to hand over\n", toName, disk.volumeID)

		return c.keepDisk(ctx, disk)
	}

	err = c.checkLocks(ctx, from, to)
	if err != nil {
		return err
	}

	reassigner, ok := c.mgr.provider.StorageManager().(volumeReassigner)
	if ok {
		return c.reassignDisk(ctx, reassigner, disk, from, to)
	}

	return c.reattachDisk(ctx, disk, from, to)
}

// reassignDisk moves the disk with the provider's reassignment. A move that
// fails ends the run. It never turns into a detach, because Proxmox deletes a
// disk that is detached from the VM that owns it.
func (c *BastionRecycleCluster) reassignDisk(ctx context.Context, reassigner volumeReassigner, disk heldDisk, from, to recycleGuest) error {
	if disk.volumeID == "" {
		return fmt.Errorf("%w: neither %s nor %s has it", ErrRecycleDiskUnknown, from, to)
	}

	_, _ = fmt.Fprintf(c.out, "    • Handing %s from %s to %s\n", disk.volumeID, from.name, to.name)

	err := reassigner.ReassignVolume(ctx, disk.volumeID, from.id, to.id, bastionDataSlot)
	if err != nil {
		return fmt.Errorf("hand %s from %s to %s: %w. %s", disk.volumeID, from, to, err, c.whereDiskIs(ctx, to, from))
	}

	// Proxmox renamed the volume to match its new owner, so read the new name
	// back rather than recording the one we sent.
	moved, err := c.findDisk(ctx, to, from)
	if err != nil {
		return fmt.Errorf("%s has the data disk now, and its new name is unknown, so run this again: %w", to, err)
	}

	if moved.guest != to {
		return fmt.Errorf("%w: the handover of %s to %s was reported as done, and %s doesn't have the disk. %s",
			ErrRecycleDiskUnknown, disk.volumeID, to, to, c.whereDiskIs(ctx, to, from))
	}

	return c.keepDisk(ctx, moved)
}

// reattachDisk moves the disk with a detach and an attach. Only Azure and
// STACKIT come here, because they have no reassignment, and a detach there
// leaves the disk in place. The disk belongs to no VM until the attach is
// done. A disk that wasn't found on either VM goes by its recorded id.
func (c *BastionRecycleCluster) reattachDisk(ctx context.Context, disk heldDisk, from, to recycleGuest) error {
	volID := disk.volumeID

	if volID == "" {
		recorded, err := c.dataVolumeID()
		if err != nil {
			return err
		}

		volID = recorded
	}

	_, _ = fmt.Fprintf(c.out, "    • Handing %s from %s to %s\n", volID, from.name, to.name)

	err := c.mgr.provider.StorageManager().DetachVolume(ctx, volID, from.id)
	if err != nil {
		return fmt.Errorf("detach %s from %s: %w", volID, from.name, err)
	}

	err = c.mgr.provider.StorageManager().AttachVolume(ctx, volID, to.id, c.mgr.bastionDataDevice())
	if err != nil {
		return fmt.Errorf("re-attach %s to %s: %w", volID, to.name, err)
	}

	return c.recordVolumeOwner(volID, to.id)
}

// recordVolumeOwner updates the state record so a later run and any teardown
// know which guest holds the disk.
func (c *BastionRecycleCluster) recordVolumeOwner(volumeID, instanceID string) error {
	res, _ := c.mgr.stateManager.GetResource(state.ResourceTypeVolume, c.mgr.bastionDataVolumeName())
	if res == nil {
		return nil
	}

	if res.Properties == nil {
		res.Properties = map[string]interface{}{}
	}

	res.Properties["vm_id"] = instanceID
	res.ID = volumeID

	err := c.mgr.stateManager.AddResource(res)
	if err != nil {
		return err
	}

	return c.mgr.stateManager.Save()
}

// RetireOriginal destroys the VM being replaced. Past this, nothing can be
// undone.
func (c *BastionRecycleCluster) RetireOriginal(ctx context.Context) error {
	id, ok, err := c.findByName(ctx, c.finalName())
	if err != nil || !ok {
		return err
	}

	_, _ = fmt.Fprintf(c.out, "    • Destroying the original %s (%s)\n", c.finalName(), id)

	return c.deleteWithoutDisk(ctx, recycleGuest{id: id, name: c.finalName()}, c.transientName())
}

// needsStart reports whether a replacement still has to be started.
//
// Adopting renames the replacement and starts it, and the journal records a
// phase before it runs, so a resume lands there after a start that already
// succeeded. Asking a running VM to start is an error on Proxmox rather than a
// no-op, which left a finished recycle reporting failure. An unknown state
// still asks for the start, because a start that is refused as redundant is
// cheaper than a bastion left stopped.
func needsStart(state cpi.ResourceState) bool {
	switch state {
	case cpi.ResourceStateActive, cpi.ResourceStateInUse:
		return false
	case cpi.ResourceStateCreating, cpi.ResourceStateAvailable, cpi.ResourceStateStopped,
		cpi.ResourceStateDeleting, cpi.ResourceStateDeleted, cpi.ResourceStateError,
		cpi.ResourceStateUnknown:
		return true
	default:
		return true
	}
}

// AdoptReplacement renames the replacement, rewrites the state entry, and
// starts it.
func (c *BastionRecycleCluster) AdoptReplacement(ctx context.Context) error {
	id, ok, err := c.findByName(ctx, c.transientName())
	if err != nil {
		return err
	}

	if !ok {
		// Already adopted on an earlier attempt.
		return nil
	}

	renamer, ok := c.mgr.provider.ComputeManager().(interface {
		RenameInstance(ctx context.Context, instanceID, name string) error
	})
	if ok {
		err := renamer.RenameInstance(c.expect(ctx, id, c.transientName()), id, c.finalName())
		if err != nil {
			return fmt.Errorf("rename %s to %s: %w", c.transientName(), c.finalName(), err)
		}
	}

	ctx = c.expect(ctx, id, c.finalName())

	// Rewrite the instance record. Leaving it stale aims the next teardown at
	// a VMID that no longer exists.
	err = c.mgr.stateManager.AddResource(&state.Resource{
		ID:       id,
		Type:     state.ResourceTypeInstance,
		Name:     c.finalName(),
		Provider: c.mgr.options.Provider,
		State:    "active",
		Properties: map[string]interface{}{
			"role":  "bastion",
			"image": c.mgr.config.Bastion.Image,
		},
	})
	if err != nil {
		return fmt.Errorf("record replacement in state: %w", err)
	}

	err = c.mgr.stateManager.Save()
	if err != nil {
		return fmt.Errorf("persist replacement in state: %w", err)
	}

	inst, err := c.mgr.provider.ComputeManager().GetInstance(ctx, id)
	if err == nil && inst != nil && !needsStart(inst.State) {
		_, _ = fmt.Fprintf(c.out, "    • Adopted %s as %s; already running\n", id, c.finalName())

		return nil
	}

	_, _ = fmt.Fprintf(c.out, "    • Adopted %s as %s; starting\n", id, c.finalName())

	return c.mgr.provider.ComputeManager().StartInstance(ctx, id)
}

// Provision runs the role's provisioning. The bastion's is `ocfp bastion
// init`, driven over SSH from the workstation, which the recycle command
// invokes separately so its long output is not buried inside a phase.
func (c *BastionRecycleCluster) Provision(_ context.Context) error {
	_, _ = fmt.Fprintln(c.out,
		"    • Replacement is up. Run `ocfp bastion init --bloc "+c.mgr.options.BlocName+"` to finish provisioning.")

	return nil
}

// Verify checks the replacement is healthy enough to hand back.
func (c *BastionRecycleCluster) Verify(ctx context.Context) error {
	id, ok, err := c.findByName(ctx, c.finalName())
	if err != nil {
		return err
	}

	if !ok {
		return ErrRecycleNoBastion
	}

	inst, err := c.mgr.provider.ComputeManager().GetInstance(c.expect(ctx, id, c.finalName()), id)
	if err != nil {
		return fmt.Errorf("verify %s: %w", c.finalName(), err)
	}

	_, _ = fmt.Fprintf(c.out, "    • %s is %s\n", c.finalName(), inst.State)

	return nil
}

// SaveJournal writes the recycle's progress into the bloc state file.
func (c *BastionRecycleCluster) SaveJournal(_ context.Context, j *recycle.Journal) error {
	blob, err := json.Marshal(j)
	if err != nil {
		return fmt.Errorf("marshal journal: %w", err)
	}

	err = c.mgr.stateManager.AddResource(&state.Resource{
		ID:       c.finalName(),
		Type:     recycleJournalResourceType,
		Name:     c.finalName(),
		Provider: c.mgr.options.Provider,
		State:    string(j.Phase),
		Properties: map[string]interface{}{
			"journal": string(blob),
		},
	})
	if err != nil {
		return err
	}

	// Flush. AddResource only mutates the in-memory state, and a journal that
	// never reaches disk is no journal at all: the next invocation reads
	// nothing, concludes the run never started, and begins again from the top.
	return c.mgr.stateManager.Save()
}

// LoadJournal reads a recycle in progress, or nil when there is none.
func (c *BastionRecycleCluster) LoadJournal(_ context.Context) (*recycle.Journal, error) {
	res, _ := c.mgr.stateManager.GetResource(recycleJournalResourceType, c.finalName())
	if res == nil {
		return nil, nil //nolint:nilnil // no journal is a normal state, not an error
	}

	blob, _ := res.Properties["journal"].(string)
	if blob == "" {
		return nil, nil //nolint:nilnil // an empty record is the same as none
	}

	var j recycle.Journal
	if err := json.Unmarshal([]byte(blob), &j); err != nil {
		return nil, fmt.Errorf("parse journal: %w", err)
	}

	return &j, nil
}

// ClearJournal removes the progress record after a successful run.
func (c *BastionRecycleCluster) ClearJournal(_ context.Context) error {
	err := c.mgr.stateManager.RemoveResource(recycleJournalResourceType, c.finalName())
	if err != nil {
		return err
	}

	return c.mgr.stateManager.Save()
}

// compile-time check that the adapter satisfies the engine's contract.
var _ recycle.Cluster = (*BastionRecycleCluster)(nil)
