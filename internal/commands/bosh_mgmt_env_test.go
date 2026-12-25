package commands

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

func TestBoshMgmtEnvReportsTheFileItWrote(t *testing.T) {
	t.Parallel()

	var asked []string

	deps := boshMgmtEnvDeps{
		write: func(_ context.Context, bloc string, overwrite bool) (jobexec.MgmtEnvFile, error) {
			asked = append(asked, bloc)
			if !overwrite {
				return jobexec.MgmtEnvFile{}, jobexec.ErrMgmtEnvExists
			}

			return jobexec.MgmtEnvFile{Path: "/d/bosh/lab-mgmt.yml", Changed: true, CommitErr: errors.New("git commit failed")}, nil
		},
		flagBloc: func() string { return "" },
		resolve:  func() string { return "lab" },
	}

	run := func(args ...string) (string, error) {
		cmd := newBoshMgmtEnvCmd(deps)
		var out bytes.Buffer

		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()

		return out.String(), err
	}

	_, err := run()
	if !errors.Is(err, jobexec.ErrMgmtEnvExists) || !strings.Contains(err.Error(), "--overwrite") {
		t.Errorf("err = %v, want ErrMgmtEnvExists naming --overwrite", err)
	}

	out, err := run("--overwrite")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"wrote /d/bosh/lab-mgmt.yml", "not committed: git commit failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q does not hold %q", out, want)
		}
	}

	if len(asked) != 2 || asked[0] != "lab" {
		t.Errorf("asked %v, want the resolved bloc", asked)
	}
}
