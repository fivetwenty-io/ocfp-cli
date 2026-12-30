package jobexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// devKit is the kit name of a kit checkout that is linked into the
// repository, which the repository holds as it is and genesis never fetches.
const devKit = blocenv.DevKit

// kitTarball is the path of the tarball of the kit name at version in the
// repository.
func (x *blocRun) kitTarball(name, version string) string {
	return filepath.Join(x.repo, ".genesis", "kits", name+"-"+version+".tar.gz")
}

// kitHeld says whether the repository holds the kit the env names: the
// tarball of the release the env file pins, or of any release when it
// names the latest.
func (x *blocRun) kitHeld(name, version string) bool {
	if version != "" {
		held, err := fileExists(x.kitTarball(name, version))

		return err == nil && held
	}

	tarballs, err := filepath.Glob(x.kitTarball(name, "*"))

	return err == nil && len(tarballs) > 0
}

// ensureKit makes sure that the repository the run points at holds the kit
// name at version, which an env file there names, the step an operator
// would otherwise do by hand before genesis can load the env. An empty
// version is the latest release. When the repository holds no tarball of
// the kit it runs genesis fetch-kit there, and a fetch that fails is a
// refusal that gives genesis's FATAL lines. It returns the kit it fetched,
// which is empty when the kit was there or is a linked checkout.
func (x *blocRun) ensureKit(ctx context.Context, step, name, version string) (string, error) {
	if name == "" || name == devKit || x.kitHeld(name, version) {
		return "", nil
	}

	// genesis fetch-kit takes name/version for a release, and the name
	// alone for the latest.
	kit := name
	if version != "" {
		kit = name + "/" + version
	}

	path, err := x.d.genesis.lookPath("genesis")
	if err != nil {
		return "", mgmtenv.Refuse(mgmtenv.CodeKitFetchFailed, "the %s repository holds no kit %s, and genesis is not on this host's PATH to fetch it: %s", x.rendered.Repo, kit, quote(err.Error()))
	}

	out := &genesisOutput{j: x.j, step: step}
	fatal := &fatalLines{}

	cmd := exec.CommandContext(ctx, path, "fetch-kit", kit) //nolint:gosec // the host's genesis and a kit name that the renderer checked
	cmd.Dir = x.repo
	cmd.Env = genesisChildEnv(x.d.genesis.environ)

	ends, err := x.runFetch(ctx, cmd, out.stream("stdout"), io.MultiWriter(out.stream("stderr"), fatal))

	out.flush()

	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}

	if logErr := reportOutput(x.j, "genesis", ends, false); logErr != nil {
		return "", logErr
	}

	if err != nil {
		code := 1

		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}

		x.listFatal = fatal.String()

		return "", mgmtenv.Refuse(mgmtenv.CodeKitFetchFailed, "genesis fetch-kit %s exited %d in the %s repository%s; the job's log holds its output", kit, code, x.rendered.Repo, x.fatalNote())
	}

	if !x.kitHeld(name, version) {
		return "", mgmtenv.Refuse(mgmtenv.CodeKitFetchFailed, "genesis fetch-kit %s finished and the %s repository still holds no kit %s", kit, x.rendered.Repo, kit)
	}

	return kit, nil
}

// runFetch runs cmd to its end with its output relayed to stdout and stderr,
// which a log that is slow to write does not turn into a failed command. It
// returns how each stream ended, and the error of the start or the wait.
func (x *blocRun) runFetch(ctx context.Context, cmd *exec.Cmd, stdout, stderr io.Writer) ([]outputEnd, error) {
	pipes, err := pipeOutput(cmd, stdout, stderr)
	if err != nil {
		return nil, err
	}

	err = cmd.Start()

	pipes.started()

	if err != nil {
		pipes.close()

		return nil, fmt.Errorf("start genesis: %w", err)
	}

	return x.d.genesis.waitRelayed(ctx, x.j, cmd, pipes, make(chan struct{}), func() bool { return ctx.Err() != nil })
}
