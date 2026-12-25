//go:build unix

package jobexec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// envWriter is the fixture of a host with no job to write the env file,
// whose bosh repository is a git checkout.
func envWriter(t *testing.T) (*mgmtFake, string, *int) {
	t.Helper()

	f := mgmtCreateWith(t)
	must(t, os.MkdirAll(filepath.Join(f.repo, ".git"), 0o700))

	commits := 0
	f.m.commit = func(context.Context, string, string) error {
		commits++

		return nil
	}

	return f, filepath.Join(f.repo, testMgmtBloc+"-mgmt.yml"), &commits
}

func TestWriteMgmtEnvWritesAndCommitsTheRenderedFile(t *testing.T) {
	t.Parallel()

	f, path, commits := envWriter(t)

	got, err := f.m.writeEnv(context.Background(), testMgmtBloc, false)
	must(t, err)

	data, err := os.ReadFile(path) //nolint:gosec // a fixture
	must(t, err)
	must(t, mgmtenv.Check(path, data))

	if got.Path != path || !got.Changed || *commits != 1 {
		t.Errorf("result %+v after %d commits", got, *commits)
	}

	if strings.Contains(string(data), "u@pve!t=s") {
		t.Error("the env file holds the API token")
	}

	// The same content again overwrites nothing, so it needs no asking.
	got, err = f.m.writeEnv(context.Background(), testMgmtBloc, false)
	must(t, err)

	if got.Changed || *commits != 1 {
		t.Errorf("second result %+v after %d commits", got, *commits)
	}
}

func TestWriteMgmtEnvOverwritesOnlyWhenAsked(t *testing.T) {
	t.Parallel()

	f, path, _ := envWriter(t)
	old := mgmtenv.Mark([]byte("genesis:\n  env: older\n"))
	must(t, os.WriteFile(path, old, 0o600))

	_, err := f.m.writeEnv(context.Background(), testMgmtBloc, false)
	if !errors.Is(err, ErrMgmtEnvExists) {
		t.Fatalf("err = %v, want ErrMgmtEnvExists", err)
	}

	if have, _ := os.ReadFile(path); string(have) != string(old) { //nolint:gosec // a fixture
		t.Error("the file was replaced without asking")
	}

	got, err := f.m.writeEnv(context.Background(), testMgmtBloc, true)
	must(t, err)

	if !got.Changed {
		t.Errorf("result %+v, want the file changed", got)
	}
}

// Asking to overwrite does not discard an edit made by hand, as the job
// does not either.
func TestWriteMgmtEnvKeepsAHandEditedFile(t *testing.T) {
	t.Parallel()

	f, path, commits := envWriter(t)
	must(t, os.WriteFile(path, []byte("genesis:\n  env: mine\n"), 0o600))

	_, err := f.m.writeEnv(context.Background(), testMgmtBloc, true)

	var r *mgmtenv.Refusal
	if !errors.As(err, &r) || r.Code != mgmtenv.CodeEnvHandEdited || *commits != 0 {
		t.Errorf("err = %v after %d commits, want %s", err, *commits, mgmtenv.CodeEnvHandEdited)
	}
}

// A second render on a node that would now pick another pool leaves the
// written one in place.
func TestWriteMgmtEnvKeepsTheWrittenStemcellPool(t *testing.T) {
	t.Parallel()

	f, path, _ := envWriter(t)
	f.m.inputs = func(bloc string) (mgmtenv.Inputs, error) {
		in, err := testMgmtInputs(bloc)
		in.Pools = nfsPools

		return in, err
	}

	_, err := f.m.writeEnv(context.Background(), testMgmtBloc, false)
	must(t, err)

	f.m.inputs = testMgmtInputs

	got, err := f.m.writeEnv(context.Background(), testMgmtBloc, true)

	var r *mgmtenv.Refusal
	if !errors.As(err, &r) || !strings.Contains(r.Reason, "stemcell_storage") {
		t.Fatalf("result %+v, err %v, want a refusal naming stemcell_storage", got, err)
	}

	data, err := os.ReadFile(path) //nolint:gosec // a fixture
	must(t, err)

	if !strings.Contains(string(data), "pve_stemcell_storage: nfs-images") {
		t.Error("the written pool was moved")
	}
}
