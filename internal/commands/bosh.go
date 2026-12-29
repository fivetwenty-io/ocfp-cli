package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/fivetwenty-io/ocfp-cli/internal/keyfile"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// errBoshOutput is returned for an --output that bosh inventory does not
// write.
var errBoshOutput = errors.New("unsupported output format")

// errGenesisMissing is returned when no genesis can be found on PATH.
var errGenesisMissing = errors.New("genesis is not on PATH")

// inventoryReadFunc reads the host's inventory, naming each director it
// leaves out to skipped.
type inventoryReadFunc func(ctx context.Context, skipped func(env string)) (boshinventory.Inventory, error)

// blocFacts are what the host records about the bloc it serves, beside
// its directors. A nil fact is one the host cannot state, as when it
// resolves no bloc, and the JSON output leaves it out.
type blocFacts struct {
	// SecretsMoved is whether the bloc's vault-migrated marker is
	// recorded, so the bloc's secrets live in its mgmt vault.
	SecretsMoved *bool `json:"secretsMoved,omitempty"`
	// StratosPresent is whether the Stratos console runs on the bloc's CF,
	// as the stratos verb's gate marker records.
	StratosPresent *bool `json:"stratosPresent,omitempty"`
	// unread names each fact left out because its marker could not be
	// read, and why.
	unread []unreadFact
}

// unreadFact is a fact of the bloc whose marker could not be read.
type unreadFact struct {
	name string
	err  error
}

// blocFactsFunc reads the facts of the bloc the host serves.
type blocFactsFunc func() blocFacts

// inventoryReport is the JSON output: the host's directors, and beside
// them the facts of the bloc it serves.
type inventoryReport struct {
	boshinventory.Inventory
	blocFacts
}

// NewBoshCmd creates the bosh command group, which reads the host's BOSH
// directors.
func NewBoshCmd() *cobra.Command {
	cmd := newBoshCmd(hostInventory, hostBlocFacts)
	cmd.AddCommand(newBoshAccessCmd(hostAccessDeps()), newBoshReadCmd(hostReadDeps()), newBoshMgmtEnvCmd(hostMgmtEnvDeps()))

	return cmd
}

// hostBlocFacts reads the facts of the bloc whose directors bosh inventory
// reads.
func hostBlocFacts() blocFacts {
	return blocFactsFor(inventoryBloc())
}

// blocFactsFor reads the facts of bloc from this host's ocfp state. An
// empty bloc states no fact.
func blocFactsFor(bloc string) blocFacts {
	if bloc == "" {
		return blocFacts{}
	}

	facts := blocFacts{} //nolint:exhaustruct // each fact is stated below once its marker is read

	facts.state("secretsMoved", &facts.SecretsMoved, func() (bool, error) { return vault.ReadBlocVaultMigrated(bloc) })
	facts.state("stratosPresent", &facts.StratosPresent, func() (bool, error) {
		return jobexec.StratosPresent(config.StateHome(), bloc)
	})

	return facts
}

// state states a fact from its marker, or leaves it out and keeps why.
func (f *blocFacts) state(name string, fact **bool, read func() (bool, error)) {
	held, err := read()
	if err != nil {
		f.unread = append(f.unread, unreadFact{name: name, err: err})

		return
	}

	*fact = &held
}

// errNoInventoryBloc is returned when bosh inventory resolves no bloc, so
// it cannot tell the bloc's own environments from any other's.
var errNoInventoryBloc = errors.New("no bloc resolves on this host; pass --bloc")

// inventoryBloc is the bloc whose directors bosh inventory reads, and whose
// facts it states: --bloc, then OCFP_BLOC, then the bloc this host is
// enrolled for, then the saved current bloc or the only bloc the config
// defines. An enrolled host's own bloc goes before the saved current bloc,
// which an operator on a shared host may have pointed at another bloc.
func inventoryBloc() string {
	return inventoryBlocOf(viper.GetString("bloc"), os.Getenv("OCFP_BLOC"), jobexec.HostBloc, currentBlocName)
}

// inventoryBlocOf resolves the bloc from flag, env, the host's enrollment,
// and current, in that order.
func inventoryBlocOf(flag, env string, enrolled func() (string, error), current func() string) string {
	if flag != "" {
		return flag
	}

	if env != "" {
		return env
	}

	if bloc, err := enrolled(); err == nil && bloc != "" {
		return bloc
	}

	return current()
}

// blocEnvs keeps the environments of bloc's own planes, the mgmt env and
// the ocf env and any env named under either. It drops every other bloc's
// envs, even one whose name starts with the bloc's own, such as
// ocfp-lab-dbell-mgmt for the bloc ocfp-lab.
func blocEnvs(bloc string) func(env string) bool {
	return func(env string) bool { return blocenv.Owns(bloc, env) }
}

// hostInventory reads the inventory of the bloc this host resolves, through
// the genesis on PATH and the bloc's own environments in the repositories
// under the host's deployments directory.
func hostInventory(ctx context.Context, skipped func(env string)) (boshinventory.Inventory, error) {
	bloc := inventoryBloc()
	if bloc == "" {
		return boshinventory.Inventory{}, errNoInventoryBloc
	}

	path, err := hostGenesis(ctx)
	if err != nil {
		return boshinventory.Inventory{}, err
	}

	return boshinventory.Read(ctx, boshinventory.Options{
		DeploymentsDir: boshinventory.HostDeploymentsDir(),
		Reader:         boshinventory.GenesisReader{Path: path},
		Skipped:        skipped,
		Pending:        jobexec.MgmtPending(config.StateHome()),
		Services:       blocenv.ServiceRepos(),
		Keep:           blocEnvs(bloc),
	})
}

// hostGenesis finds the genesis on PATH and readies the host's safe
// targets for it to run.
func hostGenesis(ctx context.Context) (string, error) {
	path, err := exec.LookPath("genesis")
	if err != nil {
		return "", errGenesisMissing
	}

	// Genesis refuses every command while two safe targets share a URL, so
	// a target safe local registered that only repeats an inception vault's
	// own target goes first. One that stays leaves Genesis to refuse, and
	// the director to be skipped.
	dropped, err := keyfile.DropRedundantLocalTargets(ctx, keyfile.DeleteSafeTarget)
	for _, name := range dropped {
		logger.Get().Infow("Removed the safe target that repeated an inception vault's own target at its URL",
			"target", name)
	}

	if err != nil {
		logger.Get().Warnw("A safe target repeats an inception vault's own target at its URL, so Genesis may "+
			"refuse to run", "error", err)
	}

	return path, nil
}

// newBoshCmd creates the bosh command group with read as the inventory's
// source and facts as the source of the bloc's facts.
func newBoshCmd(read inventoryReadFunc, facts blocFactsFunc) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bosh",
		Short: "Read the BOSH directors this host deploys",
		Long: `Read the BOSH directors that this host's Genesis deployment repositories
deploy. Bosh inventory lists each director with its version and its
deployments, and bosh access prints how to reach each director with its
read-only client.`,
	}

	cmd.AddCommand(newBoshInventoryCmd(read, facts))

	return cmd
}

// newBoshInventoryCmd creates the bosh inventory command.
func newBoshInventoryCmd(read inventoryReadFunc, facts blocFactsFunc) *cobra.Command {
	var output string

	cmd := &cobra.Command{
		Use:   "inventory",
		Short: "List the directors this host deploys, with their deployments",
		Long: `List the BOSH directors that this host's Genesis deployment repositories
deploy, with each director's version and the deployments it runs. It
reads and changes nothing else.

The repositories are the directories under DEPLOYMENTS_DIR, or under
~/ocfp/deployments when that is unset, that hold a .genesis directory.
A director is an environment of a repository whose deployment type is
bosh, and an environment is a .yml file at the top of a repository that
declares its own name as genesis.env. Each director is asked through
genesis on PATH, as "genesis <env> bosh --self env --json" and
"genesis <env> bosh --self deployments --json", in its repository.

Only the environments of one bloc are read, so a deployments directory
that several blocs share never has genesis run against another bloc's
envs. The bloc is --bloc, then OCFP_BLOC, then the bloc this host is
enrolled for, then the saved current bloc, or the only bloc the config
defines. Its environments are <bloc>-mgmt, <bloc>-ocf, and any env named
under either.

A deployment named <env>-<type>, where the repository of that type holds
the environment <env>, belongs to that environment. Every other
deployment belongs to no environment, and its environment is empty.

For each deployment an environment made, the command reads that
environment's exodus as "genesis <env> lookup --exodus ." in the
repository of the deployment's type, and keeps only the fields an
allowlist names: the kit's name, version, and features, when and by whom
it was deployed, the Genesis version, the manifest's sha1, and fields
named for an address, such as url, api_url, or system_domain. A field
whose name holds a word such as password, secret, token, key, cert, or
credential is never kept, and neither is a value that holds a private
key or a URL with a user, a query, or a fragment.

The output never holds a certificate, a client, or a credential, and
neither does an error. The JSON output is one line:

  {"directors":[{"name":"lab-mgmt","version":"282.0.1 (00000000)",
    "deployments":[{"name":"lab-mgmt-vault","environment":"lab-mgmt",
    "exodus":{"kit_name":"vault","kit_version":"2.1.0"}}]}]}

Beside the directors, the JSON output states facts of that bloc.
secretsMoved is true once the bloc's vault-migrated marker is recorded,
so its secrets live in its mgmt vault, and false while the marker is
absent. stratosPresent is true while the gate marker the stratos.deploy
job writes for the bloc's CF is on the host, once the console runs and
answers, and teardown.stratos removes it. When a fact's marker cannot be
read, the output leaves that fact out, and stderr says why.

The directors are in name order, and so are each director's deployments.
A mgmt director that the bosh.mgmt.create job has not yet deployed, or
is building now, is left out without being asked. A director that cannot
be read is left out, and stderr names it. A deployment whose exodus
cannot be read has no exodus fields. When no bloc resolves, when the
bloc has directors and none of them can be read, when genesis is not on
PATH, or when the deployments directory cannot be listed, the command
writes nothing to stdout and exits 1. A host with no director writes an
empty list and exits 0.`,
		Example: `  ocfp bosh inventory
  ocfp bosh inventory --output json`,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if output != "text" && output != "json" {
				return fmt.Errorf("%w: %q (want text or json)", errBoshOutput, output)
			}

			stderr := cmd.ErrOrStderr()

			inv, err := read(cmd.Context(), func(env string) {
				_, _ = fmt.Fprintf(stderr, "bosh inventory: the director %s could not be read and is left out\n", env)
			})
			if err != nil {
				return fmt.Errorf("bosh inventory: %w", err)
			}

			if output == "json" {
				stated := facts()
				for _, u := range stated.unread {
					_, _ = fmt.Fprintf(stderr, "bosh inventory: %s is left out: %v\n", u.name, u.err)
				}

				return writeInventoryJSON(cmd.OutOrStdout(), inventoryReport{Inventory: inv, blocFacts: stated})
			}

			return writeInventoryText(cmd.OutOrStdout(), inv)
		},
	}

	cmd.Flags().StringVar(&output, "output", "text", "output format: text|json")

	return cmd
}

// writeInventoryJSON writes inv as one line of JSON.
func writeInventoryJSON(w io.Writer, inv inventoryReport) error {
	b, err := json.Marshal(inv)
	if err != nil {
		return fmt.Errorf("encode inventory: %w", err)
	}

	_, err = fmt.Fprintln(w, string(b))

	return err
}

// writeInventoryText writes each director with its version, and each of its
// deployments under it with its environment and, when its exodus names
// them, its kit and the kit's version.
func writeInventoryText(w io.Writer, inv boshinventory.Inventory) error {
	if len(inv.Directors) == 0 {
		_, err := fmt.Fprintln(w, "No BOSH directors found.")

		return err
	}

	for _, d := range inv.Directors {
		_, err := fmt.Fprintf(w, "%s  %s\n", d.Name, d.Version)
		if err != nil {
			return err
		}

		for _, dep := range d.Deployments {
			env := dep.Environment
			if env == "" {
				env = "-"
			}

			kit := strings.TrimSpace(dep.Exodus["kit_name"] + " " + dep.Exodus["kit_version"])
			if kit != "" {
				kit = "  " + kit
			}

			_, err = fmt.Fprintf(w, "  %s  %s%s\n", dep.Name, env, kit)
			if err != nil {
				return err
			}
		}
	}

	return nil
}
