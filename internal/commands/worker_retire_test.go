package commands

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// Retire refuses to run without root, before it reads anything.
func TestWorkerRetire_NeedsRoot(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("the test runs as root, so the refusal can't be seen")
	}

	for _, args := range [][]string{{"retire"}, {"retire", "--yes"}, {"retire", "--yes", "--json"}} {
		cmd := NewWorkerCmd()
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})

		require.ErrorIs(t, cmd.Execute(), errNotRoot, args)
	}
}

func TestWorkerRetire_RefusesArguments(t *testing.T) {
	t.Parallel()

	cmd := NewWorkerCmd()
	cmd.SetArgs([]string{"retire", "ocfp-acme-prod"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	err := cmd.Execute()
	require.Error(t, err)
	require.NotErrorIs(t, err, errNotRoot)
}

// Only the bloc's name, typed out, confirms a retire.
func TestWorkerRetire_Confirm(t *testing.T) {
	t.Parallel()

	plan := workerunit.Retiring{Bloc: "ocfp-acme-prod", Version: "1.4.0", Unit: "bloc-worker@ocfp-acme-prod.service"}

	for in, want := range map[string]bool{
		"ocfp-acme-prod\n":     true,
		"  ocfp-acme-prod  \n": true,
		"ocfp-acme-prod":       true,
		"y\n":                  false,
		"yes\n":                false,
		"ocfp-other\n":         false,
		"":                     false,
	} {
		var out bytes.Buffer

		got, err := confirmRetire(strings.NewReader(in), &out, plan)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
		assert.Contains(t, out.String(), plan.Unit)
		assert.Contains(t, out.String(), "Type the bloc name to proceed")
	}
}

// The help names the separate step on the managing system's side.
func TestWorkerRetire_HelpNamesTheSeparateStep(t *testing.T) {
	t.Parallel()

	cmd := newWorkerRetireCmd()
	assert.Contains(t, cmd.Long, "workers panel")
	assert.Contains(t, cmd.Long, "talks to no managing system")
	require.NotNil(t, cmd.Flags().Lookup("yes"))
	require.NotNil(t, cmd.Flags().Lookup("json"))
}
