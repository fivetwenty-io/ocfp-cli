package commands

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/shieldfresh"
)

func runShieldFreshness(t *testing.T, rep shieldfresh.Report, err error, args ...string) (string, error) {
	t.Helper()

	cmd := newShieldFreshnessCmd(func(context.Context) (shieldfresh.Report, error) { return rep, err })

	var out bytes.Buffer

	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)

	runErr := cmd.ExecuteContext(context.Background())

	return out.String(), runErr
}

func TestShieldFreshnessPrintsOneLine(t *testing.T) {
	t.Parallel()

	rep := shieldfresh.Report{Available: true, Jobs: []shieldfresh.Job{{Name: "vault", LastSuccess: 1, Status: "stale"}}}

	out, err := runShieldFreshness(t, rep, nil, "--output", "json")
	require.NoError(t, err)
	assert.Equal(t, `{"available":true,"jobs":[{"name":"vault","lastSuccess":1,"status":"stale"}]}`+"\n", out)

	out, err = runShieldFreshness(t, rep, nil)
	require.NoError(t, err)
	assert.Equal(t, "vault  stale  1970-01-01T00:00:01Z\n", out)

	out, err = runShieldFreshness(t, shieldfresh.Report{Reason: "not-deployed", Jobs: []shieldfresh.Job{}}, nil)
	require.NoError(t, err)
	assert.Equal(t, "Backup status is not available: not-deployed.\n", out)
}

func TestShieldFreshnessFailsWithNothingOnStdout(t *testing.T) {
	t.Parallel()

	out, err := runShieldFreshness(t, shieldfresh.Report{}, shieldfresh.ErrUnread, "--output", "json")
	require.ErrorIs(t, err, shieldfresh.ErrUnread)
	assert.Empty(t, out)
}
