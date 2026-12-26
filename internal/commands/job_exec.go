package commands

import (
	"fmt"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/spf13/cobra"
)

// ownerStoreFunc opens the owner record store in dir.
type ownerStoreFunc func(dir string) *ownerrecord.DirStore

// NewJobCmd creates the job command, which runs signed jobs on a bastion and
// answers signed wire contract queries.
func NewJobCmd() *cobra.Command {
	return newJobCmd(ownerrecord.NewDirStore, ownerrecord.DefaultDir)
}

// newJobCmd creates the job command with newStore to open the owner record
// store and ownerDefault as the default of --owner-dir.
func newJobCmd(newStore ownerStoreFunc, ownerDefault string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "job",
		Short: "Run signed jobs on a bastion",
		Long: `Run signed jobs on a bastion.

A job request is signed by the instance that the bastion's owner record
names. The job command checks every request against that record before it
runs anything. Job exec runs a request, and job contract answers a signed
query for the wire contract this host reads.`,
	}

	cmd.AddCommand(newJobExecCmd(newStore, ownerDefault))
	cmd.AddCommand(newJobContractCmd(newStore, ownerDefault))
	cmd.AddCommand(newJobVerbCmd())

	return cmd
}

// newJobVerbCmd creates the command that job exec starts, from the binary it
// is, to run each verb in a process of its own. It is hidden because only job
// exec runs it.
func newJobVerbCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "verb",
		Short: "Run one verb for the job exec that started it",
		Long: `Run one verb for the job exec that started this process.

Job exec writes a start line on stdin that names the verb, and then reads
the verb's records from stdout. A start line from a job exec of another
version is refused before the verb runs. A cancel line, or the end of
stdin, tells the verb to stop at its next safe point and undo what it has
done.`,
		Args:          cobra.NoArgs,
		Hidden:        true,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			code := jobexec.ServeVerb(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
			if code == 0 {
				return nil
			}

			return &ExitError{Code: code}
		},
	}
}

func newJobExecCmd(newStore ownerStoreFunc, ownerDefault string) *cobra.Command {
	var spoolRoot, ownerDir string

	cmd := &cobra.Command{
		Use:   "exec",
		Short: "Run one signed job request from stdin",
		Long: `Read one signed job request as a line of JSON on stdin, check it against
the owner record, run it, and write its progress stream to stdout.

The job keeps its own copy of the stream in a spool under --spool-root, so
a job whose caller goes away still runs to the end. Sending the same request
again attaches to that job and replays its stream from the start.

A request whose action is cancel asks the job it names to stop. It passes
the same owner checks as any other request, and it never starts a job. A
cancel of a job with no spool on this host is refused with JOB_NOT_FOUND,
and a cancel of a job that a run of an older wire contract started is
refused with WIRE_CONTRACT_UNSUPPORTED. Otherwise the cancel leaves a
marker in the job's spool and attaches to the job, the same way a repeated
request does, so stdout carries the job's stream. The job stops at its next
safe point and undoes what it has done. A job that has not stopped once its
verb's cancel budget has passed is killed along with every process it
started. A job that left work undone, because an undo did not run or
failed, says so in a warning before its stream ends. Once the stream ends,
stderr names the outcome as stopped, killed, or already_finished, and the
command exits as it does for any job: 0 when the job succeeded and 1
otherwise, so 1 for a job that stopped or was killed.

A request whose action is attach asks for the stream of a job that this
host already has. It passes the same owner checks, it never starts a job,
and it never changes one. An attach to a job with no spool on this host is
refused with JOB_NOT_FOUND. A caller that knows its job started sends an
attach in place of the same request again, because a request to run a job
whose spool is gone starts that job a second time.

A request whose action is wire-contract is refused with
JOB_REQUEST_INVALID, because only job contract answers it.

A request that is not signed by the owner, that names an org or a bloc
other than the ones the owner record names, or that the owner record cannot
vouch for, is refused before anything runs: the stream carries the refusal
code, stderr names it, and the command exits 2. The command exits 0 when the
job succeeds and 1 for any other failure.

An --owner-dir that is not the default as written, but that leads to the
default directory or to a directory under it, is refused before the request
is read, and the command exits 1. So is a --spool-root that leads to the
owner directory in use or to the default directory, to a directory under
either, or to a directory that holds either. A flag that names a symbolic
link to a directory that does not exist yet is refused the same way. So are
a custom --owner-dir, and a --spool-root used with one, when a directory or
link above the nearest existing directory on the default directory's path
fails the ownership and mode check.`,
		Example: `  ocfp job exec --spool-root /data/ocfp-jobs < request.json
  ocfp job exec --spool-root /data/ocfp-jobs < cancel-request.json`,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// A caller that goes away closes the read end of stdout, and a
			// lost terminal or ssh session sends SIGHUP. The job must then
			// get an error from its next write and finish into the spool,
			// rather than be killed by either signal.
			signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)

			if err := absoluteFlag("--spool-root", spoolRoot); err != nil {
				return failed(cmd, "job exec", 1, err)
			}

			if err := absoluteFlag("--owner-dir", ownerDir); err != nil {
				return failed(cmd, "job exec", 1, err)
			}

			if err := refuseDefaultReach("--owner-dir", ownerDir, ownerDefault); err != nil {
				return failed(cmd, "job exec", 1, err)
			}

			if err := refuseSpoolOverlap(spoolRoot, ownerDir, ownerDefault); err != nil {
				return failed(cmd, "job exec", 1, err)
			}

			err := jobexec.Run(cmd.Context(), jobexec.Options{
				SpoolRoot: spoolRoot,
				Owner:     newStore(ownerDir),
				Stdin:     cmd.InOrStdin(),
				Stdout:    cmd.OutOrStdout(),
				CancelOutcome: func(jobID string, outcome progress.CancelOutcome) {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "job exec: cancel of job %s: %s\n", jobID, outcome)
				},
			})
			if err == nil {
				return nil
			}

			code := 1
			if _, ok := progress.AsRefusal(err); ok {
				code = 2
			}

			return failed(cmd, "job exec", code, err)
		},
	}

	cmd.Flags().StringVar(&spoolRoot, "spool-root", "", "absolute path of the directory that holds one spool per job")
	cmd.Flags().StringVar(&ownerDir, "owner-dir", ownerDefault, "absolute path of the directory that holds the owner record")
	_ = cmd.MarkFlagRequired("spool-root")

	return cmd
}

// absoluteFlag refuses a flag whose path is not absolute, because a job runs
// from whatever directory its caller left it in.
func absoluteFlag(flag, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s must be an absolute path, not %q", flag, path)
	}

	return nil
}

// failed writes what failed to stderr and returns an *ExitError with code.
func failed(cmd *cobra.Command, what string, code int, err error) error {
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", what, err)

	return &ExitError{Code: code, Err: err}
}
