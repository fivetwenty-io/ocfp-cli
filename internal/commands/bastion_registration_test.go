package commands

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion"
)

type registrationCall struct {
	bloc, provider, address string
}

// bastionRegistrationUnderRoot runs "ocfp bastion registration" with the
// writer replaced by one that records what it was asked and returns path
// and err.
func bastionRegistrationUnderRoot(t *testing.T, path string, werr error) (*cobra.Command, *bytes.Buffer, *[]registrationCall) {
	t.Helper()

	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "OCFP_HOME"} {
		t.Setenv(key, t.TempDir())
	}

	viper.Reset()
	t.Cleanup(viper.Reset)

	var calls []registrationCall

	saved := writeRegistrationFromRecordFn
	writeRegistrationFromRecordFn = func(_ context.Context, _ bastion.RegistrationSources, bloc, provider, address string) (string, error) {
		calls = append(calls, registrationCall{bloc, provider, address})

		return path, werr
	}

	t.Cleanup(func() { writeRegistrationFromRecordFn = saved })

	out := &bytes.Buffer{}
	root := &cobra.Command{Use: "ocfp", SilenceUsage: true, SilenceErrors: true} //nolint:exhaustruct // Only the flags matter here.
	root.PersistentFlags().String("config", "", "config file path")
	require.NoError(t, viper.BindPFlag("config", root.PersistentFlags().Lookup("config")))
	root.AddCommand(NewBastionCmd())
	root.SetOut(out)
	root.SetErr(out)

	return root, out, &calls
}

func TestBastionRegistrationWritesTheFileForTheBloc(t *testing.T) { //nolint:paralleltest // NewBastionCmd binds flags into the global viper
	root, out, calls := bastionRegistrationUnderRoot(t, "/data/ocfp/lab-dry/registration.json", nil)
	root.SetArgs([]string{"bastion", "registration", "--bloc", "lab-dry", "--config", blocConfigFile(t)})

	require.NoError(t, root.Execute())
	assert.Equal(t, []registrationCall{{"lab-dry", "aws", "10.0.0.9:22"}}, *calls)
	assert.Contains(t, out.String(), "/data/ocfp/lab-dry/registration.json")
}

func TestBastionRegistrationNeedsABloc(t *testing.T) { //nolint:paralleltest // NewBastionCmd binds flags into the global viper
	root, _, calls := bastionRegistrationUnderRoot(t, "", nil)
	root.SetArgs([]string{"bastion", "registration"})

	require.ErrorIs(t, root.Execute(), ErrBlocIsRequired)
	assert.Empty(t, *calls)
}

func TestBastionRegistrationPassesARefusalOn(t *testing.T) { //nolint:paralleltest // NewBastionCmd binds flags into the global viper
	refusal := errors.New("the bastion presents another key") //nolint:err113 // a test fake
	root, _, _ := bastionRegistrationUnderRoot(t, "", refusal)
	root.SetArgs([]string{"bastion", "registration", "--bloc", "lab-dry", "--config", blocConfigFile(t)})

	require.ErrorIs(t, root.Execute(), refusal)
}

func TestBastionActionsNameRegistration(t *testing.T) {
	t.Parallel()

	assert.Contains(t, ErrUnknownBastionAction("x").Error(), "registration")
	assert.Contains(t, NewBastionCmd().Long, "bastion registration")
}
