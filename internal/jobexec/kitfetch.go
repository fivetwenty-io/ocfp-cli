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

// ensureKit makes sure that the repository holds the kit the env file names,
// the step an operator would otherwise do by hand before genesis can load the
// env. When it holds no tarball of the kit it runs genesis fetch-kit in the
// repository, and a fetch that fails is a refusal that gives genesis's FATAL
// lines. It returns what the step's summary adds, which is nothing when the
// kit was there.
func (x *blocRun) ensureKit(ctx context.Context, step string) (string, error) {
	name, version := x.in.Kit, x.rendered.KitVersion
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

		return "", mgmtenv.Refuse(mgmtenv.CodeKitFetchFailed, "genesis fetch-kit %s exited %d in the %s repository%s; the job's log holds its output", kit, code, x.rendered.Repo, x.fatalNote())
	}

	if !x.kitHeld(name, version) {
		return "", mgmtenv.Refuse(mgmtenv.CodeKitFetchFailed, "genesis fetch-kit %s finished and the %s repository still holds no kit %s", kit, x.rendered.Repo, kit)
	}

	return fmt.Sprintf(", and genesis fetched kit %s into the %s repository", kit, x.rendered.Repo), nil
}
