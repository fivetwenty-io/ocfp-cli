package jobexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshaccess"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshread"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestid"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guestpower"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// The verbs that change the power of one guest on Proxmox VE or the node that
// it is on, or that start a backup of it. None of them forces a guest off, and
// none deletes anything.
const (
	verbPVEStart    = "pve.start"
	verbPVEShutdown = "pve.shutdown"
	verbPVEReboot   = "pve.reboot"
	verbPVEMigrate  = "pve.migrate"
	verbPVEBackup   = "pve.backup"
)

// The request variables of the verbs. The guest is named by its VMID, and
// what the requester saw of it by the seen value of `ocfp pve guests`. A
// verb that stops or moves the guest also takes the guest's name as somebody
// typed it. The name confirms the request and proves nothing of whose guest
// it is. A move also takes the node that the guest goes to, and a backup the
// storage.
const (
	envPVEVMID    = "OCFP_PVE_VMID"
	envPVESeen    = "OCFP_PVE_SEEN"
	envPVEName    = "OCFP_PVE_NAME"
	envPVETarget  = "OCFP_PVE_TARGET"
	envPVEStorage = "OCFP_PVE_STORAGE"
)

// pvePowerEnvNames are the request variables of the verbs.
func pvePowerEnvNames() []string {
	return []string{envPVEVMID, envPVESeen, envPVEName, envPVETarget, envPVEStorage}
}

// The codes the verbs refuse with, beside those of the packages guests and
// guestpower. They are part of the contract with whoever reads a verb's
// output, so they never change.
const (
	codePVERequestInvalid   = "PVE_REQUEST_INVALID"
	codePVEGuestNotOwned    = "PVE_GUEST_NOT_OWNED"
	codePVEOwnersUnread     = "PVE_OWNERS_UNREAD"
	codePVEGuestProtected   = "PVE_GUEST_PROTECTED"
	codePVEGuestChanged     = "PVE_GUEST_CHANGED"
	codePVENameMismatch     = "PVE_NAME_MISMATCH"
	codePVEGuestRunning     = "PVE_GUEST_RUNNING"
	codePVEGuestStopped     = "PVE_GUEST_STOPPED"
	codePVEGuestLocked      = "PVE_GUEST_LOCKED"
	codePVETargetRefused    = "PVE_TARGET_REFUSED"
	codePVEStorageRefused   = "PVE_STORAGE_REFUSED"
	codePVEBackupIncomplete = "PVE_BACKUP_INCOMPLETE"
	codePVEBackupLimit      = "PVE_BACKUP_LIMIT"
	codePVEDirectorBusy     = "PVE_DIRECTOR_BUSY"
	codePVEDirectorUnread   = "PVE_DIRECTOR_UNREAD"
	codePVEVMNotCurrent     = "PVE_VM_NOT_CURRENT"
	codePVEStateMissing     = "PVE_STATE_MISSING"
	codePVEPowerCheckFailed = "PVE_CHECK_INCOMPLETE"
)

// pvePowerState names the directory of the state home that holds what the
// verbs record, and the verbs' kind of run.
const pvePowerState = "pve-power"

// The steps of the verbs.
const (
	pvePowerStepCheck   = "check"
	pvePowerStepRequest = "request"
	pvePowerStepWait    = "wait"
	pvePowerStepVerify  = "verify"
)

// pvePowerBudget is how long a verb has to stop once a cancel arrives. What
// Proxmox VE has begun can't be taken back, so the verb goes on following it
// for pvePowerGrace and only then stops.
const (
	pvePowerBudget = 60 * time.Second
	pvePowerGrace  = 45 * time.Second
)

// pvePowerCheckTime bounds the check, which asks each director of the bloc.
const pvePowerCheckTime = 3 * time.Minute

// pveSeen matches the seen value of a guest.
var pveSeen = regexp.MustCompile(`^[0-9a-f]{32}$`)

//nolint:gochecknoglobals // the verbs' registration, which the table needs
var (
	_ = registerVerb(verbs, &verbErrs, verb{name: verbPVEStart, cancelBudget: pvePowerBudget, run: runPVEStart})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbPVEShutdown, cancelBudget: pvePowerBudget, run: runPVEShutdown})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbPVEReboot, cancelBudget: pvePowerBudget, run: runPVEReboot})
	_ = registerVerb(verbs, &verbErrs, verb{name: verbPVEMigrate, cancelBudget: pvePowerBudget, run: runPVEMigrate})
)

// pvePower is one of the verbs, with what it reads from its host made
// explicit.
type pvePower struct {
	verb   string
	action guestpower.Action

	// vmid, seen, name, target, and storage are what the request holds.
	vmid, seen, name, target, storage string

	bloc   func() (string, error)
	config func(bloc string) (*config.Config, error)
	open   func(cfg *config.Config) (guestpower.Client, error)

	// identity reads what marks a guest as the bloc's own.
	identity func(ctx context.Context, bloc string) (guests.Identity, error)

	// vm asks a director of the bloc for the VM whose CID is accepts, and
	// whether it also holds that VM as an orphan.
	vm func(ctx context.Context, director string, is func(cid string) bool) (boshaccess.VMStanding, bool, error)

	// idle asks a director of the bloc whether nothing is going on in the
	// deployment, or anywhere when deployment is empty.
	idle func(ctx context.Context, director, deployment string) (bool, error)

	// deployments is the directory that holds the deployment repositories,
	// and locks takes the locks of the environments in it.
	deployments string
	locks       envLocks

	// wait and verify are how the work and then the guest are followed, and
	// grace is how long that goes on after a cancel.
	wait, verify guestpower.Pace
	grace        time.Duration

	now func() time.Time
}

func runPVEStart(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostPVEPower(verbPVEStart, guestpower.Start).run(ctx, j)
}

func runPVEShutdown(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostPVEPower(verbPVEShutdown, guestpower.Shutdown).run(ctx, j)
}

func runPVEReboot(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostPVEPower(verbPVEReboot, guestpower.Reboot).run(ctx, j)
}

func runPVEMigrate(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	s := hostPVEPower(verbPVEMigrate, guestpower.Migrate)
	s.wait.For = pveMoveTime

	return s.run(ctx, j)
}

// hostPVEPower is one of the verbs as it runs on the bastion.
func hostPVEPower(name string, action guestpower.Action) pvePower {
	root := hostDeploymentsDir()

	return pvePower{
		verb: name, action: action,
		vmid: os.Getenv(envPVEVMID), seen: os.Getenv(envPVESeen), name: os.Getenv(envPVEName),
		target: os.Getenv(envPVETarget), storage: os.Getenv(envPVEStorage),
		bloc:   boshBloc,
		config: func(bloc string) (*config.Config, error) { return config.LoadWithParams("", bloc) },
		open:   guestpower.Open,
		identity: func(ctx context.Context, bloc string) (guests.Identity, error) {
			o, err := directorOptions(ctx, root)
			if err != nil {
				return guests.Identity{}, err
			}

			id, err := guestid.Read(ctx, bloc, root, o.Reader, o.Pending)
			id.MACs = guestid.HostMACs()

			return id, err //nolint:wrapcheck // the caller names only its class
		},
		vm: func(ctx context.Context, director string, is func(string) bool) (boshaccess.VMStanding, bool, error) {
			o, err := directorOptions(ctx, root)
			if err != nil {
				return boshaccess.VMStanding{}, false, err
			}

			return askDirector(ctx, o, director, is)
		},
		idle: func(ctx context.Context, director, deployment string) (bool, error) {
			o, err := directorOptions(ctx, root)
			if err != nil {
				return false, err
			}

			return askIdle(ctx, o, director, deployment)
		},
		deployments: root, locks: hostEnvLocks(),
		wait:   guestpower.Pace{Every: 2 * time.Second, For: 5 * time.Minute},
		verify: guestpower.Pace{Every: 2 * time.Second, For: time.Minute},
		grace:  pvePowerGrace, now: time.Now,
	}
}

// directorOptions is how the directors under root are read with the genesis
// on PATH.
func directorOptions(ctx context.Context, root string) (boshaccess.Options, error) {
	path, err := exec.LookPath("genesis")
	if err != nil {
		return boshaccess.Options{}, fmt.Errorf("find genesis: %w", err)
	}

	// A target that stays leaves genesis to refuse, and the director then
	// counts as one that can't be read.
	_, _ = hostSafeTidy(ctx)

	return boshaccess.Options{
		DeploymentsDir: root, Reader: boshinventory.GenesisReader{Path: path},
		Pending: MgmtPending(config.StateHome()),
	}, nil
}

// askDirector asks the director name how it holds a VM. The list of orphaned
// VMs takes the director's admin client, and the rest its read-only one.
func askDirector(ctx context.Context, o boshaccess.Options, name string, is func(string) bool) (boshaccess.VMStanding, bool, error) {
	d, err := oneDirector(ctx, o, name)
	if err != nil {
		return boshaccess.VMStanding{}, false, err
	}

	vm, err := boshaccess.FindVM(ctx, d, is)
	if err != nil {
		return boshaccess.VMStanding{}, false, err //nolint:wrapcheck // the caller names only its class
	}

	admin, err := boshaccess.ReadAdmin(ctx, o, name)
	if err != nil {
		return boshaccess.VMStanding{}, false, boshaccess.ErrDirectorUnread
	}

	orphans, err := boshread.Read(ctx, admin, boshread.OrphanedVMs)
	if err != nil || orphans.Truncated {
		return boshaccess.VMStanding{}, false, boshaccess.ErrDirectorUnread
	}

	return vm, slices.ContainsFunc(orphans.Items, func(i boshread.Item) bool { return is(i.CID) }), nil
}

// oneDirector reads how the director name is reached.
func oneDirector(ctx context.Context, o boshaccess.Options, name string) (boshaccess.Director, error) {
	o.Keep = func(env string) bool { return env == name }

	access, err := boshaccess.Read(ctx, o)
	if err != nil || len(access.Directors) != 1 {
		return boshaccess.Director{}, boshaccess.ErrDirectorUnread
	}

	return access.Directors[0], nil
}

// pvePowerRun is one run of a verb.
type pvePowerRun struct {
	s pvePower
	j Job

	bloc string
	vmid int

	// region is the node that the bloc's config names.
	region string

	pve   guestpower.Client
	id    guests.Identity
	guest guests.Sight

	// releases give back the locks the run holds.
	releases []func()

	// upid is the work that Proxmox VE does for the request, and asked is
	// when it was asked for. A run that goes on with the work of an earlier
	// one has both before it sends anything.
	upid  string
	asked time.Time
}

// run checks the guest, sends the request, and follows it. A cancel stops
// the verb before the request and not after it.
func (s pvePower) run(ctx context.Context, j Job) (int, error) {
	x := &pvePowerRun{s: s, j: j} //nolint:exhaustruct // the check fills the rest

	defer func() {
		for _, r := range slices.Backward(x.releases) {
			r()
		}
	}()

	b := newBlocRun(blocDeploy{}, blocKind{verb: s.verb, state: pvePowerState}, j) //nolint:exhaustruct // the verb deploys nothing

	code, err := b.runSteps(ctx, []blocStep{{pvePowerStepCheck, codedStep(codePVEPowerCheckFailed, x.check)}})
	if err != nil || code != 0 {
		return code, err
	}

	err = j.Checkpoint()
	if err != nil {
		return 0, err
	}

	ctx, stop := s.pastCancel(ctx, j)
	defer stop()

	steps := []blocStep{{pvePowerStepRequest, x.request}, {pvePowerStepWait, x.wait}, {pvePowerStepVerify, x.verify}}
	if s.action == guestpower.Backup {
		// It changes nothing of the guest that a look could verify.
		steps = []blocStep{{pvePowerStepRequest, x.request}, {pvePowerStepWait, x.begun}}
	}

	for _, step := range steps {
		code, err = b.step(step.name, func() (string, int, error) { return codedStep(string(guestpower.CodeOutcomeUnknown), step.run)(ctx) })
		if err != nil || code != 0 {
			return code, err
		}
	}

	return 0, nil
}

// pastCancel returns a context that ends s.grace after a cancel of j.
func (s pvePower) pastCancel(ctx context.Context, j Job) (context.Context, func()) {
	ctx, stop := context.WithCancel(ctx)

	go func() {
		select {
		case <-ctx.Done():
			return
		case <-j.Done():
		}

		select {
		case <-ctx.Done():
		case <-time.After(s.grace):
			stop()
		}
	}()

	return ctx, stop
}

// pveRefused is err, from a package that reads or changes Proxmox VE, as the
// verb's refusal.
func pveRefused(err error) error {
	var (
		read   *guests.Error
		change *guestpower.Error
	)

	switch {
	case errors.As(err, &change):
		return mgmtenv.Refuse(string(change.Code), "%s", change.Text)
	case errors.As(err, &read):
		return mgmtenv.Refuse(string(read.Code), "%s", strings.TrimPrefix(read.Error(), string(read.Code)+": "))
	default:
		return stepFailed(errors.New("the read of Proxmox VE failed"))
	}
}

// check decides whether the guest may take the action, from reads made now.
func (x *pvePowerRun) check(ctx context.Context) (string, int, error) {
	ctx, stop := context.WithTimeout(ctx, pvePowerCheckTime)
	defer stop()

	err := x.prepare(ctx)
	if err != nil {
		return "", 0, err
	}

	// The first look finds the locks to take, and the second is the one
	// that counts, since the guest may change until they are held.
	for _, next := range []func(context.Context) error{x.look, x.lock, x.look} {
		err = next(ctx)
		if err != nil {
			return "", 0, err
		}
	}

	going, err := x.earlier(ctx)
	if err != nil {
		return "", 0, err
	}

	if going {
		return fmt.Sprintf("an earlier run asked for this, and Proxmox VE is still at work on VM %d, so this run follows that", x.vmid), 0, nil
	}

	for _, next := range []func(context.Context) error{x.ready, x.current, x.movable, x.storable} {
		err = next(ctx)
		if err != nil {
			return "", 0, err
		}
	}

	return fmt.Sprintf("VM %d on node %s is the bloc's own and may take this change", x.vmid, x.guest.Node), 0, nil
}

// named reports whether the action takes the guest's name. A start and a
// backup stop nothing, so they take none.
func (s pvePower) named() bool { return s.action != guestpower.Start && s.action != guestpower.Backup }

// confirmed reports whether the request has the name that the action takes.
func (s pvePower) confirmed() bool {
	if !s.named() {
		return s.name == ""
	}

	return guests.IsName(s.name)
}

// prepare reads the request, the bloc and its config, and the bloc's
// directors.
func (x *pvePowerRun) prepare(ctx context.Context) error {
	vmid, err := strconv.Atoi(x.s.vmid)
	if err != nil || vmid < minVMID || vmid > maxVMID || !pveSeen.MatchString(x.s.seen) {
		return mgmtenv.Refuse(codePVERequestInvalid, "the request doesn't name a guest by its VMID and by what was seen of it")
	}

	if !x.s.confirmed() {
		return mgmtenv.Refuse(codePVERequestInvalid, "a shutdown, a reboot, or a move needs the guest's name to confirm it, and a start or a backup takes none")
	}

	if !x.s.targeted() {
		return mgmtenv.Refuse(codePVERequestInvalid, "a move needs the name of the node that the guest goes to, and no other change takes one")
	}

	if !x.s.stored() {
		return mgmtenv.Refuse(codePVERequestInvalid, "a backup needs the name of the storage that it goes to, and no other change takes one")
	}

	x.vmid = vmid

	x.bloc, err = x.s.bloc()
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodePVEConfigMissing, "the bloc this host serves cannot be read from its enrollment")
	}

	cfg, err := x.s.config(x.bloc)
	if err != nil {
		return mgmtenv.Refuse(blocenv.CodePVEConfigMissing, "the bloc config of %s cannot be loaded", x.bloc)
	}

	x.region = cfg.Region

	x.pve, err = x.s.open(cfg)
	if errors.Is(err, leftover.ErrConfig) {
		return mgmtenv.Refuse(blocenv.CodePVEConfigMissing, "the bloc config of %s does not say how to reach Proxmox VE", x.bloc)
	}

	if err != nil {
		return pveRefused(err)
	}

	x.id, err = x.s.identity(ctx, x.bloc)
	if err != nil {
		return mgmtenv.Refuse(string(guests.CodeBlocUnreadable), "the deployments of %s on this host cannot be read", x.bloc)
	}

	return nil
}

// look reads the guest, and refuses one that the bloc can't prove is its
// own or that may not take the action.
func (x *pvePowerRun) look(ctx context.Context) error {
	guest, proved, err := guests.Look(ctx, x.pve, x.id, x.vmid)
	if err != nil {
		return pveRefused(err)
	}

	if !proved {
		return x.unproved(ctx)
	}

	if why := guestpower.Refusal(guest.Kind, x.s.action); why != "" {
		return mgmtenv.Refuse(codePVEGuestProtected, "VM %d may not take this change: %s", x.vmid, why)
	}

	if x.s.named() && guest.Name != x.s.name {
		return mgmtenv.Refuse(codePVENameMismatch, "VM %d doesn't have the name that the request confirms, so look at it again first", x.vmid)
	}

	// The locks that the run holds are those of the first look.
	if x.releases != nil && (guest.Director != x.guest.Director || guest.Deployment != x.guest.Deployment) {
		return mgmtenv.Refuse(codePVEGuestChanged, "VM %d has changed since it was seen, so look at it again first", x.vmid)
	}

	x.guest = guest

	return nil
}

// unproved is the refusal of a guest that isn't proved. It says no more of
// one that exists than of one that doesn't.
func (x *pvePowerRun) unproved(ctx context.Context) error {
	if x.s.action == guestpower.Start && x.stateless(ctx) {
		return mgmtenv.Refuse(codePVEStateMissing,
			"VM %d is tagged as the management director of %s, and no create-env state for it is left on this host, so nothing proves that it is the present one. This is the case that a create of the director refuses with %s. Nothing was changed. Start that VM in Proxmox VE and recover its state, and don't delete it, since its disk holds the director's database; %s",
			x.vmid, x.bloc, mgmtenv.CodeVMExists, mgmtNoStateDoc)
	}

	if len(x.id.Unread) > 0 {
		return mgmtenv.Refuse(codePVEOwnersUnread, "VM %d isn't proved to be the bloc's own, and the directors %s couldn't be asked whether it is theirs", x.vmid, strings.Join(x.id.Unread, ", "))
	}

	return mgmtenv.Refuse(codePVEGuestNotOwned, "no VM %d is proved to be the bloc's own", x.vmid)
}

// stateless reports whether the guest has the tag of the bloc's management
// director and that director has no create-env state.
func (x *pvePowerRun) stateless(ctx context.Context) bool {
	mgmt := x.bloc + blocenv.MgmtSuffix

	t, ok := x.director(mgmt)
	if !ok {
		return false
	}

	_, err := guestid.State(t.dir, mgmt)
	if !errors.Is(err, guestid.ErrNoState) {
		return false
	}

	vms, err := leftover.Deployed(ctx, x.pve, mgmt+"-"+mgmtRepo)

	return err == nil && slices.ContainsFunc(vms, func(vm leftover.VM) bool { return vm.VMID == strconv.Itoa(x.vmid) })
}

// director is the environment that deploys the director name.
func (x *pvePowerRun) director(name string) (genesisTarget, bool) {
	envs, err := boshinventory.DirectorEnvs(x.s.deployments, func(env string) bool { return env == name })
	if err != nil || len(envs) != 1 {
		return genesisTarget{}, false
	}

	return genesisTarget{name: envs[0].Name, dir: envs[0].Dir}, true
}

// lock takes the locks of whatever else may change the guest: its director
// and its own deployment, or for a VM that ocfp made the bloc's teardown.
func (x *pvePowerRun) lock(ctx context.Context) error {
	if x.guest.Director == "" {
		release, err := x.s.locks.claimHosts(ctx, x.bloc)
		if err == nil {
			x.releases = append(x.releases, release)
		}

		return err
	}

	t, ok := x.director(x.guest.Director)
	if !ok {
		return mgmtenv.Refuse(string(guests.CodeBlocUnreadable), "the environment of the director %s cannot be found on this host", x.guest.Director)
	}

	targets := []genesisTarget{t}

	// A deployment that Genesis didn't make has no environment here, and
	// the director's own lock covers it.
	all, err := genesisInfo{deployments: x.s.deployments}.targets() //nolint:exhaustruct // only the list is read
	if err != nil {
		return stepFailed(errors.New("the environments on this host cannot be listed"))
	}

	for _, e := range all {
		if e != t && e.name+"-"+deploymentType(e.dir) == x.guest.Deployment {
			targets = append(targets, e)
		}
	}

	for _, e := range targets {
		release, err := x.s.locks.claim(ctx, e)
		if err != nil {
			return err
		}

		x.releases = append(x.releases, release)
	}

	return nil
}

// ready refuses a guest that is another than the requester saw, that is
// already as the action would leave it, or that Proxmox VE is changing.
func (x *pvePowerRun) ready(context.Context) error {
	g := x.guest

	switch {
	case g.State == guests.StateRunning && x.s.action == guestpower.Start:
		return mgmtenv.Refuse(codePVEGuestRunning, "VM %d is running already", x.vmid)
	case g.State == guests.StateStopped && (x.s.action == guestpower.Shutdown || x.s.action == guestpower.Reboot):
		return mgmtenv.Refuse(codePVEGuestStopped, "VM %d is stopped already", x.vmid)
	case g.State != guests.StateRunning && g.State != guests.StateStopped:
		return mgmtenv.Refuse(string(guests.CodeReadFailed), "Proxmox VE doesn't say whether VM %d is running", x.vmid)
	case g.Lock != "":
		return mgmtenv.Refuse(codePVEGuestLocked, "Proxmox VE has VM %d locked for %s", x.vmid, g.Lock)
	case g.Busy:
		return mgmtenv.Refuse(codePVEGuestLocked, "Proxmox VE is at work on VM %d", x.vmid)
	case g.Seen != x.s.seen:
		return mgmtenv.Refuse(codePVEGuestChanged, "VM %d has changed since it was seen, so look at it again first", x.vmid)
	}

	return nil
}

// current refuses to start or move a VM that a newer one may have replaced.
// Two machines would have one address after such a start. A director says
// which VM its instance uses. The management director's own VM has no
// director to ask, so it must be the one in the create-env state.
func (x *pvePowerRun) current(ctx context.Context) error {
	left, danger := "left it stopped", "starting it could give two machines one address"

	switch x.s.action {
	case guestpower.Start:
	case guestpower.Migrate:
		left, danger = "left it where it is", "it was replaced or orphaned"
	case guestpower.Shutdown, guestpower.Reboot, guestpower.Backup:
		return nil
	}

	is := func(cid string) bool {
		vmid, token, err := leftover.ParseVMCID(cid)

		return err == nil && vmid == x.vmid && token == x.guest.Token
	}

	switch x.guest.Kind {
	case guests.KindDirector:
		t, _ := x.director(x.guest.Director)

		st, err := guestid.State(t.dir, x.guest.Director)
		if err != nil {
			return mgmtenv.Refuse(codePVEStateMissing, "the create-env state of %s cannot be read, so nothing proves that VM %d is the present director; %s", x.guest.Director, x.vmid, mgmtNoStateDoc)
		}

		if st.VMID != x.vmid || st.VMToken != x.guest.Token {
			return mgmtenv.Refuse(codePVEVMNotCurrent, "the create-env state of %s names another VM than %d, so this one was replaced", x.guest.Director, x.vmid)
		}
	case guests.KindBosh:
		vm, orphaned, err := x.s.vm(ctx, x.guest.Director, is)

		switch {
		case err != nil:
			return mgmtenv.Refuse(codePVEDirectorUnread, "the director %s didn't say whether VM %d is the present VM of an instance, so this run %s", x.guest.Director, x.vmid, left)
		case orphaned || !vm.Current:
			return mgmtenv.Refuse(codePVEVMNotCurrent, "no instance of the director %s uses VM %d, so %s", x.guest.Director, x.vmid, danger)
		case vm.Locked:
			return mgmtenv.Refuse(codePVEDirectorBusy, "the director %s is changing the deployment %s", x.guest.Director, vm.Deployment)
		}
	case guests.KindArtifacts, guests.KindBastion, guests.KindHolder, guests.KindParker, guests.KindStemcell:
	}

	return nil
}

// request sends the request, unless the run goes on with an earlier one. It
// records that it will before it does, and then what Proxmox VE called the
// work, so that a later run can find the work of one that died.
func (x *pvePowerRun) request(ctx context.Context) (string, int, error) {
	if x.upid != "" {
		return "nothing was sent, since an earlier run sent the request", 0, nil
	}

	x.asked = x.s.now()

	err := x.record()
	if err != nil {
		return "", 0, mgmtenv.Refuse(codePVEPowerCheckFailed, "the request cannot be recorded on this host, so it was not sent")
	}

	x.upid, err = x.send(ctx)
	if err != nil {
		var e *guestpower.Error
		if errors.As(err, &e) && e.Code == guestpower.CodeOutcomeUnknown {
			return "", 0, x.unknown(ctx, e.Text)
		}

		x.forget()

		return "", 0, pveRefused(err)
	}

	err = x.record()
	if err != nil {
		err = x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: pvePowerStepRequest, Message: "what Proxmox VE called the work could not be recorded, so a later run could not find it"}) //nolint:exhaustruct // a warning
		if err != nil {
			return "", 0, err
		}
	}

	return fmt.Sprintf("Proxmox VE took the request to %s VM %d", x.s.word(), x.vmid), 0, nil
}

// unknown is the refusal of a request whose end nobody can tell.
func (x *pvePowerRun) unknown(ctx context.Context, why string) error {
	if x.s.action == guestpower.Backup {
		return x.maybeBegun(why)
	}

	return mgmtenv.Refuse(string(guestpower.CodeOutcomeUnknown), "%s. The %s of VM %d may have happened, so look at the VM and its recent work before asking again.%s", why, x.s.word(), x.vmid, x.whereabouts(ctx))
}

// wait follows the work to its end.
func (x *pvePowerRun) wait(ctx context.Context) (string, int, error) {
	end, err := guestpower.Wait(ctx, x.pve, x.upid, x.s.wait)
	if err != nil {
		var e *guestpower.Error
		if errors.As(err, &e) {
			return "", 0, x.unknown(ctx, e.Text)
		}

		return "", 0, err //nolint:wrapcheck // Wait returns no other error
	}

	x.forget()

	switch end {
	case guestpower.Failed:
		why := x.whereabouts(ctx)
		if x.s.action == guestpower.Shutdown || x.s.action == guestpower.Reboot {
			why = " A guest that doesn't shut down in time keeps running, because it is never forced off."
		}

		return "", 0, mgmtenv.Refuse(string(guestpower.CodeTaskFailed), "Proxmox VE could not %s VM %d, and its own log of that work says why.%s", x.s.word(), x.vmid, why)
	case guestpower.Warnings:
		err = x.j.Emit(progress.Event{Kind: progress.EventWarning, Step: pvePowerStepWait, Message: fmt.Sprintf("Proxmox VE ended its work on VM %d with warnings, which its own log of that work holds", x.vmid)}) //nolint:exhaustruct // a warning
		if err != nil {
			return "", 0, err
		}
	case guestpower.OK, guestpower.Running:
	}

	return fmt.Sprintf("Proxmox VE ended its work on VM %d", x.vmid), 0, nil
}

// verify reads the guest, which is what says that the change is there.
func (x *pvePowerRun) verify(ctx context.Context) (string, int, error) {
	if x.s.action == guestpower.Migrate {
		return x.arrived(ctx)
	}

	err := guestpower.Verify(ctx, x.pve, x.s.action, x.guest.Node, x.vmid, x.asked, x.s.verify)
	if err != nil {
		return "", 0, pveRefused(err)
	}

	if x.s.action == guestpower.Shutdown {
		return fmt.Sprintf("VM %d is stopped", x.vmid), 0, nil
	}

	return fmt.Sprintf("VM %d is running", x.vmid), 0, nil
}

// pvePowerPath is the directory of what the verbs record for a bloc.
func pvePowerPath(stateHome, bloc string) string {
	return filepath.Join(stateHome, pvePowerState, bloc)
}
