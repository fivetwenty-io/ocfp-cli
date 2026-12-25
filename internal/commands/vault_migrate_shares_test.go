package commands

import (
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/output"
)

func TestVaultMigrateForceDoesNotStateTheSharesAreSaved(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		args         []string
		force, saved bool
	}{
		{nil, false, false},
		{[]string{"--force"}, true, false},
		{[]string{"--unseal-shares-saved"}, false, true},
		{[]string{"--force", "--unseal-shares-saved"}, true, true},
	} {
		cmd := newVaultMigrateCmd()

		err := cmd.ParseFlags(tc.args)
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}

		opts := vaultMigrateOptions(cmd, true, output.ModeConcise)
		if opts.Force != tc.force || opts.UnsealSharesSaved != tc.saved || !opts.DryRun || opts.OutputMode != output.ModeConcise {
			t.Errorf("%v: options = %+v", tc.args, opts)
		}
	}
}

func TestVaultMigrateHelpSaysWhatKeepsTheInceptionVault(t *testing.T) {
	t.Parallel()

	cmd := newVaultMigrateCmd()

	if !strings.Contains(cmd.Long, "--unseal-shares-saved") {
		t.Error("the help does not say what --unseal-shares-saved does")
	}

	if !strings.Contains(cmd.Flags().Lookup("unseal-shares-saved").Usage, "outside both") {
		t.Error("the usage of --unseal-shares-saved does not say that the inception vault is no place for the shares")
	}

	if !strings.Contains(cmd.Flags().Lookup("force").Usage, "--unseal-shares-saved") {
		t.Error("the usage of --force does not say that it keeps the inception vault")
	}
}

func TestVaultMigrateRefusesTheSharesFlagWhereNothingIsRemoved(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--unseal-shares-saved", "--record-only"},
		{"--unseal-shares-saved", "--source", "/secret/a"},
		{"--unseal-shares-saved", "--dest", "/secret/b"},
	} {
		cmd := newVaultMigrateCmd()
		cmd.SetArgs(args)
		cmd.SetOut(new(strings.Builder))
		cmd.SetErr(new(strings.Builder))

		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "unseal-shares-saved") {
			t.Errorf("%v: Execute = %v", args, err)
		}
	}
}
