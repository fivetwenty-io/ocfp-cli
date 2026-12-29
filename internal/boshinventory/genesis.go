package boshinventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// envDeploymentsDir names the variable a host sets to the directory that
// holds its deployment repositories.
const envDeploymentsDir = "DEPLOYMENTS_DIR"

// callBudget is how long one Genesis call may run before it is stopped.
const callBudget = 90 * time.Second

// maxOutput is the most bytes of one Genesis call's output that are read.
// A director's deployment list is far smaller, and a call that writes more
// is refused rather than held.
const maxOutput = 4 << 20

// ErrDirectorUnread is returned when a director's answer cannot be read:
// Genesis could not run, failed, wrote too much, or wrote no table that
// names what was asked. It never carries what Genesis wrote, which can hold
// a director's address or a client name.
var ErrDirectorUnread = errors.New("the director's answer could not be read")

// HostDeploymentsDir is the directory that holds the host's deployment
// repositories: DEPLOYMENTS_DIR when the host sets it, and ~/ocfp/deployments
// otherwise. It is empty when neither can be found.
func HostDeploymentsDir() string {
	dir := os.Getenv(envDeploymentsDir)
	if dir != "" {
		return dir
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}

	return filepath.Join(home, "ocfp", "deployments")
}

// GenesisReader asks a director through the host's genesis, as
// `genesis <env> bosh --self <command> --json` in the environment's
// repository. Genesis's error stream is dropped, and its output is read only
// for the field asked for.
type GenesisReader struct {
	// Path is the genesis executable to run.
	Path string
}

// boshTables is the part of bosh's --json output that holds its tables.
type boshTables struct {
	Tables []struct {
		Rows []map[string]any `json:"Rows"`
	} `json:"Tables"`
}

// Version returns the version the director reports in `bosh env`.
func (g GenesisReader) Version(ctx context.Context, dir, env string) (string, error) {
	rows, err := g.rows(ctx, dir, env, "env")
	if err != nil {
		return "", err
	}

	if len(rows) != 1 {
		return "", ErrDirectorUnread
	}

	v, ok := rows[0]["version"].(string)
	if !ok || v == "" {
		return "", ErrDirectorUnread
	}

	return v, nil
}

// Deployments returns the names of the deployments in `bosh deployments`.
func (g GenesisReader) Deployments(ctx context.Context, dir, env string) ([]string, error) {
	rows, err := g.rows(ctx, dir, env, "deployments")
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(rows))

	for _, r := range rows {
		n, ok := r["name"].(string)
		if !ok || n == "" {
			return nil, ErrDirectorUnread
		}

		names = append(names, n)
	}

	return names, nil
}

// Missing asks the director for deployment by name, with HeldArgs, and
// reports whether it says that it holds none.
func (g GenesisReader) Missing(ctx context.Context, dir, env, deployment string) bool {
	out, exit, err := g.output(ctx, dir, env, HeldArgs(deployment, "--self")...)

	return err == nil && HeldFrom(exit, out) == HeldNot
}

// rows runs one bosh command against the director env deploys and returns
// the rows of the first table it printed.
func (g GenesisReader) rows(ctx context.Context, dir, env, command string) ([]map[string]any, error) {
	out, err := g.run(ctx, dir, env, "bosh", "--self", command, "--json")
	if err != nil {
		return nil, err
	}

	return firstTable(out)
}

// run is output for a genesis that has to succeed.
func (g GenesisReader) run(ctx context.Context, dir, env string, args ...string) ([]byte, error) {
	out, exit, err := g.output(ctx, dir, env, args...)
	if err != nil || exit != 0 {
		return nil, ErrDirectorUnread
	}

	return out, nil
}

// output runs `genesis <env> <args>` in dir and returns what it wrote to
// stdout and its exit code. The args are the reader's own words, and names
// of the Genesis form. The genesis carries the read-only marker, so a build
// of the env it reads does not take it for a run that changes it.
func (g GenesisReader) output(ctx context.Context, dir, env string, args ...string) ([]byte, int, error) {
	if !envName.MatchString(env) {
		return nil, 0, ErrDirectorUnread
	}

	cctx, cancel := context.WithTimeout(ctx, callBudget)
	defer cancel()

	cmd := exec.CommandContext(cctx, g.Path, append([]string{env}, args...)...) //nolint:gosec // the host's genesis, a name of the Genesis form, and fixed words
	cmd.Dir = dir

	cmd.Env = append(os.Environ(), ReadOnlyGenesis)
	cmd.Stdin = nil
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second

	var out limitedBuffer

	out.max = maxOutput
	cmd.Stdout = &out

	err := cmd.Run()

	// A genesis that a signal ended, or that ran out of time, gave no answer
	// of its own.
	var exit *exec.ExitError
	if out.over || cctx.Err() != nil || (err != nil && (!errors.As(err, &exit) || !exit.Exited())) {
		return nil, 0, ErrDirectorUnread
	}

	return out.Bytes(), cmd.ProcessState.ExitCode(), nil
}

// firstTable reads the rows of the first table in bosh's --json output.
func firstTable(out []byte) ([]map[string]any, error) {
	var t boshTables

	if decodeBosh(out, &t) != nil || len(t.Tables) == 0 {
		return nil, ErrDirectorUnread
	}

	return t.Tables[0].Rows, nil
}

// decodeBosh reads bosh's --json output into v. The output is read from its
// first line that opens an object, so a line that Genesis writes ahead of
// bosh's answer is passed over.
func decodeBosh(out []byte, v any) error {
	start := 0

	for start < len(out) && out[start] != '{' {
		next := bytes.IndexByte(out[start:], '\n')
		if next < 0 {
			return ErrDirectorUnread
		}

		start += next + 1
	}

	if json.NewDecoder(bytes.NewReader(out[start:])).Decode(v) != nil {
		return ErrDirectorUnread
	}

	return nil
}

// limitedBuffer holds at most max bytes and marks itself over when more
// were written. It accepts every write, so the writer is never blocked or
// failed early. The buffer is a field rather than embedded, so that a copy
// into it never takes bytes.Buffer's ReadFrom past the bound.
type limitedBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
}

// Write keeps p while the buffer has room and marks the buffer over once
// it has none.
func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.over || b.buf.Len()+len(p) > b.max {
		b.over = true

		return len(p), nil
	}

	return b.buf.Write(p)
}

// Bytes returns what the buffer holds.
func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }
