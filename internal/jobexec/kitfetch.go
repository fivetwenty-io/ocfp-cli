package jobexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// devKit is the kit name of a kit checkout that is linked into the
// repository, which the repository holds as it is and genesis never fetches.
const devKit = "dev"

// kitHeld says whether the repository holds the kit the env names: a
// tarball of any version, since the env file asks for the latest.
func (x *blocRun) kitHeld(name string) bool {
	tarballs, err := filepath.Glob(filepath.Join(x.repo, ".genesis", "kits", name+"-*.tar.gz"))

	return err == nil && len(tarballs) > 0
}

// ensureKit makes sure that the repository holds the kit the env file names,
// the step an operator would otherwise do by hand before genesis can load the
// env. When it holds no tarball of the kit it runs genesis fetch-kit in the
// repository, and a fetch that fails is a refusal that gives genesis's FATAL
// lines. It returns what the step's summary adds, which is nothing when the
// kit was there.
func (x *blocRun) ensureKit(ctx context.Context, step string) (string, error) {
	name := x.in.Kit
	if name == "" || name == devKit || x.kitHeld(name) {
		return "", nil
	}

	path, err := x.d.genesis.lookPath("genesis")
	if err != nil {
		return "", mgmtenv.Refuse(mgmtenv.CodeKitFetchFailed, "the %s repository holds no kit %s, and genesis is not on this host's PATH to fetch it: %s", x.rendered.Repo, name, quote(err.Error()))
	}

	out := &genesisOutput{j: x.j, step: step}
	fatal := &fatalLines{}

	cmd := exec.CommandContext(ctx, path, "fetch-kit", name) //nolint:gosec // the host's genesis and a kit name that the renderer checked
	cmd.Dir = x.repo
	cmd.Env = genesisChildEnv(x.d.genesis.environ)
	cmd.Stdout = out.stream("stdout")
	cmd.Stderr = io.MultiWriter(out.stream("stderr"), fatal)
	cmd.WaitDelay = genesisPipeGrace

	err = cmd.Run()

	out.flush()

	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}

	if err != nil {
		code := 1

		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}

		x.listFatal = fatal.String()

		return "", mgmtenv.Refuse(mgmtenv.CodeKitFetchFailed, "genesis fetch-kit %s exited %d in the %s repository%s; the job's log holds its output", name, code, x.rendered.Repo, x.fatalNote())
	}

	if !x.kitHeld(name) {
		return "", mgmtenv.Refuse(mgmtenv.CodeKitFetchFailed, "genesis fetch-kit %s finished and the %s repository still holds no kit %s", name, x.rendered.Repo, name)
	}

	return fmt.Sprintf(", and genesis fetched kit %s into the %s repository", name, x.rendered.Repo), nil
}
