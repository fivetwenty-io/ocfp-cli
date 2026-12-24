package commands

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshread"
)

func runBoshRead(t *testing.T, args ...string) (string, []string, error) {
	t.Helper()

	var asked []string

	cmd := newBoshReadCmd(boshReadDeps{
		read: func(_ context.Context, bloc, director string, kind boshread.Kind, _ *zap.SugaredLogger) (boshread.Result, error) {
			asked = append(asked, bloc, director, string(kind))

			return boshread.Result{Director: director, Kind: kind, Items: []boshread.Item{}, Skipped: []string{}}, nil
		},
		flagBloc: func() string { return "" },
		resolve:  func() string { return "lab" },
		log:      func() *zap.SugaredLogger { return zap.NewNop().Sugar() },
	})

	var stdout bytes.Buffer

	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)

	err := cmd.ExecuteContext(context.Background())

	return stdout.String(), asked, err
}

func TestBoshReadWritesOneLineForAKindInTheList(t *testing.T) {
	t.Parallel()

	out, asked, err := runBoshRead(t, "orphan-disks", "--director", "lab-mgmt")
	if err != nil {
		t.Fatal(err)
	}

	want := `{"director":"lab-mgmt","kind":"orphan-disks","items":[],"skipped":[],"truncated":false}` + "\n"
	if out != want || strings.Join(asked, " ") != "lab lab-mgmt orphan-disks" {
		t.Errorf("wrote %q after asking %v", out, asked)
	}
}

func TestBoshReadRefusesWhatIsNotAReadOfTheList(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--director", "lab-mgmt"},
		{"/deployments", "--director", "lab-mgmt"},
		{"variables"},
		{"variables", "--director", "../lab"},
		{"variables", "--director", "lab-mgmt", "--output", "yaml"},
		{"variables", "lab", "extra", "--director", "lab-mgmt"},
	} {
		out, asked, err := runBoshRead(t, args...)
		if err == nil || out != "" || len(asked) != 0 {
			t.Errorf("%v wrote %q, asked %v, and returned %v", args, out, asked, err)
		}
	}
}
