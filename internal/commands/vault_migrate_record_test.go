package commands

import (
	"strings"
	"testing"
)

func TestVaultMigrateOffersRecordOnly(t *testing.T) {
	t.Parallel()

	cmd := newVaultMigrateCmd()

	flag := cmd.Flags().Lookup("record-only")
	if flag == nil || flag.DefValue != "false" {
		t.Fatalf("--record-only = %v", flag)
	}

	if !strings.Contains(cmd.Long, "--record-only") {
		t.Error("the help does not say what --record-only does")
	}
}

func TestVaultMigrateRecordOnlyRefusesManualPaths(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--record-only", "--source", "/secret/a"},
		{"--record-only", "--dest", "/secret/b"},
	} {
		cmd := newVaultMigrateCmd()
		cmd.SetArgs(args)
		cmd.SetOut(new(strings.Builder))
		cmd.SetErr(new(strings.Builder))

		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "record-only") {
			t.Errorf("%v: Execute = %v", args, err)
		}
	}
}
