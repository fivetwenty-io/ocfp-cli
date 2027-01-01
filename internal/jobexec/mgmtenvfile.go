package jobexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// ErrMgmtEnvExists is a mgmt env file that holds other content than the
// render's, when the caller did not ask to overwrite it.
var ErrMgmtEnvExists = errors.New("the mgmt env file exists and holds other content")

// MgmtEnvFile is what WriteMgmtEnv did.
type MgmtEnvFile struct {
	// Path is the env file's path, and Changed whether it was written.
	Path    string
	Changed bool

	// PoolNote says which stemcell pool the render chose over the one the
	// bloc names, and why, and is empty when it chose none.
	PoolNote string

	// CommitErr is why a written file was not committed to its repository.
	CommitErr error
}

// WriteMgmtEnv renders the mgmt BOSH env file of bloc on this host, as the
// mgmt create job does, and writes it into the bosh deployment repository
// without running a job or a deploy. It replaces an existing file that
// holds other content only when overwrite is set, and never one that was
// edited by hand.
func WriteMgmtEnv(ctx context.Context, bloc string, overwrite bool) (MgmtEnvFile, error) {
	return hostMgmtCreate().writeEnv(ctx, bloc, overwrite)
}

// writeEnv is WriteMgmtEnv against the host m describes.
func (m mgmtCreate) writeEnv(ctx context.Context, bloc string, overwrite bool) (MgmtEnvFile, error) {
	in, err := m.inputs(bloc)
	if err != nil {
		return MgmtEnvFile{}, err
	}

	in.Written, err = m.writtenPool(bloc)
	if err != nil {
		return MgmtEnvFile{}, err
	}

	rendered, err := mgmtenv.Render(in)
	if err != nil {
		return MgmtEnvFile{}, err
	}

	repo := filepath.Join(m.genesis.deployments, mgmtRepo)

	info, err := os.Stat(filepath.Join(repo, ".genesis"))
	if err != nil || !info.IsDir() {
		return MgmtEnvFile{}, mgmtenv.Refuse(mgmtenv.CodeConfigMissing, "the deployments directory has no %s repository, a directory with a .genesis directory in it, to hold the env file", mgmtRepo)
	}

	paths := mgmtPaths{env: rendered.Env, repo: repo, state: mgmtStateDir(m.stateHome, rendered.Env)}
	p := mgmtPreflight{paths: paths, procs: m.procs, aside: m.aside, self: m.self, boshProcs: m.boshProcs}

	// The job's lock and process check keep this write off an env that a
	// deploy is reading.
	unlock, err := p.lockEnv()
	if err != nil {
		return MgmtEnvFile{}, err
	}

	defer unlock()

	err = p.checkBusy()
	if err != nil {
		return MgmtEnvFile{}, err
	}

	if rendered.UnfitPool != nil {
		return MgmtEnvFile{}, rendered.UnfitPool
	}

	out := MgmtEnvFile{Path: paths.envFile(), PoolNote: rendered.StemcellPoolNote}

	if !overwrite {
		have, err := os.ReadFile(out.Path)

		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return MgmtEnvFile{}, fmt.Errorf("read the env file of %s: %w", paths.env, err)
		case !bytes.Equal(have, mgmtenv.Mark(rendered.Body)):
			return MgmtEnvFile{}, fmt.Errorf("%w: %s", ErrMgmtEnvExists, out.Path)
		}
	}

	out.Changed, err = mgmtenv.Write(out.Path, rendered.Body)
	if err != nil {
		return MgmtEnvFile{}, err
	}

	git, err := fileExists(filepath.Join(repo, ".git"))
	if out.Changed && err == nil && git && m.commit != nil {
		out.CommitErr = m.commit(ctx, repo, filepath.Base(out.Path))
	}

	return out, nil
}
