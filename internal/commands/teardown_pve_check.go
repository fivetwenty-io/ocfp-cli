package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// The codes `ocfp teardown pve-check` refuses with. Each one is part of
// the command's contract with whoever reads its output, so none of them
// ever changes once it ships.
const (
	// codePVELeftover is a check that found VMs or volumes of the mgmt
	// director still on Proxmox VE.
	codePVELeftover = "TEARDOWN_PVE_LEFTOVER"

	// codePVERescueMissing is a bloc with no local rescue export, or a
	// --rescue directory that holds no create-env state.
	codePVERescueMissing = "TEARDOWN_PVE_RESCUE_MISSING"

	// codePVERescueInvalid is a create-env state that does not parse, or
	// that names nothing to look for, or a bloc name that cannot name a
	// rescue.
	codePVERescueInvalid = "TEARDOWN_PVE_RESCUE_INVALID"

	// codePVEConfigMissing is a bloc config that cannot be loaded, is not a
	// Proxmox VE bloc, or lacks an endpoint or credentials.
	codePVEConfigMissing = "TEARDOWN_PVE_CONFIG_MISSING"

	// codePVECheckFailed is a check that could not read all of Proxmox VE.
	codePVECheckFailed = "TEARDOWN_PVE_CHECK_FAILED"
)

// pveCheckTimeout bounds the whole check.
const pveCheckTimeout = 10 * time.Minute

// pveCheckError is a refusal of the check under one of the codes above.
// Its reason names paths, VMIDs, nodes, and volumes, and never a
// credential or a config value.
type pveCheckError struct {
	Code   string
	Reason string
	Err    error
}

func (e *pveCheckError) Error() string {
	if e.Err == nil {
		return e.Code + ": " + e.Reason
	}

	return e.Code + ": " + e.Reason + ": " + e.Err.Error()
}

func (e *pveCheckError) Unwrap() error {
	return e.Err
}

func pvckRefuse(code string, err error, format string, args ...any) *pveCheckError {
	return &pveCheckError{Code: code, Reason: fmt.Sprintf(format, args...), Err: err}
}

// pveChecker runs one check of what a bloc's mgmt director left on
// Proxmox VE.
type pveChecker struct {
	bloc string

	// rescue is the rescue directory to read, or "" for the newest export
	// under root.
	rescue string

	// root is the bloc's local rescue directory.
	root string

	// load returns the bloc's config, and dial a reader of the Proxmox VE
	// API it names. Tests replace both.
	load func() (*config.Config, error)
	dial func(*config.Config) (leftover.Getter, error)

	out io.Writer
}

func newTeardownPVECheckCmd() *cobra.Command {
	var rescue string

	//nolint:exhaustruct // Using zero values for optional fields
	cmd := &cobra.Command{
		Use:   "pve-check",
		Short: "Check Proxmox VE for what the bloc's mgmt director left",
		Long: `Pve-check reports every VM and volume that the bloc's deleted mgmt
director left on Proxmox VE. Run it on this machine after teardown.mgmt-bosh
has run bosh delete-env. This machine has the rescue that the check reads, and
it keeps that copy after the bastion is gone. The check only reads, and it
deletes nothing.

The check reads the mgmt director's create-env state from a rescue that
'ocfp teardown rescue-export' copied here. By default that is the newest
complete export under the bloc's local state in
~/.local/state/ocfp/<bloc>/rescue, which OCFP_HOME or XDG_STATE_HOME moves
when set, and --rescue names another one. It reaches Proxmox VE with the
endpoint and credentials of the bloc's ocfp config.

A VM is the director's when it has the VMID the state records and the same
VM token, when its tags name the director as its owner, or when its
description names the director's deployment. A volume is the director's when
the state names it, when Proxmox VE names one of those VMs as its owner, when
its name carries one of their VMIDs, or when a guest holds it under the
director's disk serial. Proxmox VE renames a volume that moves to another
guest, so before it calls a volume left over, the check reads the config of
every VM and container on the cluster and of each of their snapshots. A
volume that another guest claims without the director's disk serial is
listed as skipped and is not counted.

When nothing is left, the command says so and exits 0. Otherwise it lists
each item by VMID, node, and volume ID and refuses. A node that is not
online, a storage that is not available, or any read that fails stops the
check, because what it cannot see it cannot report as gone.

The command prints VMIDs, nodes, and volume IDs, and never a credential.

Refusal codes: TEARDOWN_PVE_LEFTOVER, TEARDOWN_PVE_RESCUE_MISSING,
TEARDOWN_PVE_RESCUE_INVALID, TEARDOWN_PVE_CONFIG_MISSING, and
TEARDOWN_PVE_CHECK_FAILED.`,
		Example: `  # Check against the newest rescue export in the bloc's local state
  ocfp --bloc production teardown pve-check

  # Check against a rescue export somewhere else
  ocfp --bloc production teardown pve-check --rescue /secure/rescues/20261210T150405Z`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTeardownPVECheck(cmd, rescue)
		},
	}

	cmd.Flags().StringVar(&rescue, "rescue", "", "rescue export directory to read (default: the newest one in the bloc's local state)")

	return cmd
}

func runTeardownPVECheck(cmd *cobra.Command, rescue string) error {
	cmd.SilenceUsage = true

	bloc := viper.GetString("bloc")
	if bloc == "" {
		return ErrBlocIsRequired
	}

	if !rescueExportBlocPattern.MatchString(bloc) {
		return pvckRefuse(codePVERescueInvalid, nil, "the bloc name %q cannot name a rescue", bloc)
	}

	root := ""
	if home := config.StateHome(); home != "" {
		root = filepath.Join(home, bloc, "rescue")
	}

	configFile := viper.GetString("config")

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	x := &pveChecker{
		bloc:   bloc,
		rescue: rescue,
		root:   root,
		load:   func() (*config.Config, error) { return config.LoadWithParams(configFile, bloc) },
		dial:   leftover.Dial,
		out:    cmd.OutOrStdout(),
	}

	return x.check(ctx)
}

// check runs the check and reports what it found.
func (x *pveChecker) check(ctx context.Context) error {
	dir, err := x.rescueDir()
	if err != nil {
		return err
	}

	id, err := x.identity(dir)
	if err != nil {
		return err
	}

	cfg, err := x.load()
	if err != nil {
		// A config error can quote the file it failed on, so only its
		// class is named.
		return pvckRefuse(codePVEConfigMissing, nil, "the ocfp config for bloc %s cannot be loaded, so check the bloc's entry in the config file", x.bloc)
	}

	g, err := x.dial(cfg)
	if err != nil {
		return pvckRefuse(codePVEConfigMissing, err, "bloc %s cannot reach Proxmox VE", x.bloc)
	}

	_, _ = fmt.Fprintf(x.out, "Checking Proxmox VE for what the mgmt director of bloc %s left, from the rescue in %s.\n", x.bloc, dir)

	if id.Deployment == "" {
		_, _ = fmt.Fprintf(x.out, "The rescue holds no manifest name, so VMs are matched by VMID and owner tag only.\n")
	}

	ctx, cancel := context.WithTimeout(ctx, pveCheckTimeout)
	defer cancel()

	rep, err := leftover.Check(ctx, g, id)
	if err != nil {
		return pvckRefuse(codePVECheckFailed, err, "the check of bloc %s stopped before it could read everything", x.bloc)
	}

	_, _ = fmt.Fprintf(x.out, "Read %d nodes, %d guests, and %d volumes.\n", rep.Nodes, rep.Guests, rep.Volumes)

	for _, it := range rep.Skipped {
		_, _ = fmt.Fprintf(x.out, "Skipped %s.\n", it)
	}

	if len(rep.Leftovers) == 0 {
		_, _ = fmt.Fprintf(x.out, "Nothing is left on Proxmox VE for the mgmt director of bloc %s.\n", x.bloc)

		return nil
	}

	items := make([]string, 0, len(rep.Leftovers))

	_, _ = fmt.Fprintf(x.out, "Still on Proxmox VE:\n")

	for _, it := range rep.Leftovers {
		_, _ = fmt.Fprintf(x.out, "  %s\n", it)

		items = append(items, it.String())
	}

	return pvckRefuse(codePVELeftover, nil, "%d of the mgmt director's items are still on Proxmox VE for bloc %s: %s", len(items), x.bloc, strings.Join(items, "; "))
}

// rescueDir returns the rescue to read: --rescue when given, else the
// newest complete export under the bloc's local rescue directory that
// holds the create-env state.
func (x *pveChecker) rescueDir() (string, error) {
	state := x.bloc + "-mgmt-state.json"

	if x.rescue != "" {
		if !isRegularFile(filepath.Join(x.rescue, state)) {
			return "", pvckRefuse(codePVERescueMissing, nil, "%s holds no %s, so name a rescue export with --rescue", x.rescue, state)
		}

		return x.rescue, nil
	}

	missing := pvckRefuse(codePVERescueMissing, nil,
		"bloc %s has no complete rescue export holding %s, so run 'ocfp --bloc %s teardown rescue-export' or name one with --rescue",
		x.bloc, state, x.bloc)

	if x.root == "" {
		return "", missing
	}

	entries, err := os.ReadDir(x.root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", missing
		}

		return "", pvckRefuse(codePVERescueMissing, err, "the bloc's local rescue directory cannot be read")
	}

	var names []string

	for _, e := range entries {
		if !e.IsDir() || strings.HasSuffix(e.Name(), rescueExportIncompleteSuffix) {
			continue
		}

		if _, perr := time.Parse(rescueExportTimeFormat, e.Name()); perr != nil {
			continue
		}

		if isRegularFile(filepath.Join(x.root, e.Name(), state)) {
			names = append(names, e.Name())
		}
	}

	if len(names) == 0 {
		return "", missing
	}

	sort.Strings(names)

	return filepath.Join(x.root, names[len(names)-1]), nil
}

// identity reads what marks the director on Proxmox VE from the rescue's
// create-env state and the name in its manifest.
func (x *pveChecker) identity(dir string) (leftover.Identity, error) {
	statePath := filepath.Join(dir, x.bloc+"-mgmt-state.json")

	raw, err := os.ReadFile(statePath) //nolint:gosec // a path the operator named or the bloc's own rescue
	if err != nil {
		return leftover.Identity{}, pvckRefuse(codePVERescueMissing, nil, "%s cannot be read", statePath)
	}

	id, err := leftover.ParseState(raw)
	if err != nil {
		return leftover.Identity{}, pvckRefuse(codePVERescueInvalid, err, "%s cannot say what to look for", statePath)
	}

	manifest, err := os.ReadFile(filepath.Join(dir, x.bloc+"-mgmt.yml")) //nolint:gosec // as above
	if err == nil {
		id.Deployment = leftover.ManifestName(manifest)
	}

	return id, nil
}

func isRegularFile(path string) bool {
	info, err := os.Lstat(path)

	return err == nil && info.Mode().IsRegular()
}
