package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshinventory"
)

// The host's inventory leaves out a director that hides one of the bloc's
// services from genesis's login, so a hidden service never reads as gone.
func TestHostInventoryAsksForTheServicesADirectorDoesNotList(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  string
		wantErr error
	}{
		"gone":   {`status code '404' response '{\"code\":70000,\"description\":\"x\"}'`, nil},
		"hidden": {`status code '401' response '{\"code\":600000,\"description\":\"x\"}'`, boshinventory.ErrNoDirectorRead},
		"down":   {`connect: connection refused`, boshinventory.ErrNoDirectorRead},
	} {
		t.Run(name, func(t *testing.T) {
			newSafeTargetHarness(t, "ops")

			root := t.TempDir()
			for _, repo := range []string{"bosh", "shield"} {
				require.NoError(t, os.MkdirAll(filepath.Join(root, repo, ".genesis"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(root, repo, ".genesis", "config"), []byte("deployment_type: "+repo+"\n"), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(root, repo, "ops-mgmt.yml"), []byte("genesis:\n  env: ops-mgmt\n"), 0o600))
			}

			writeFakeExecutable(t, filepath.Join(os.Getenv("HOME"), "bin"), "genesis", `case "$*" in
*" env --json") echo '{"Tables":[{"Rows":[{"version":"284.0.0"}]}]}' ;;
*" deployments --json") echo '{"Tables":[{"Rows":[]}]}' ;;
"ops-mgmt bosh --self --deployment=ops-mgmt-shield manifest --json")
	cat <<'JSON'
{"Lines":["Finding deployment: Director responded with non-successful `+tc.answer+`"]}
JSON
	exit 1 ;;
*) exit 9 ;;
esac
`)
			t.Setenv("DEPLOYMENTS_DIR", root)
			t.Setenv("OCFP_BLOC", "ops")

			inv, err := hostInventory(t.Context(), nil)
			require.ErrorIs(t, err, tc.wantErr)

			if tc.wantErr == nil {
				require.Len(t, inv.Directors, 1)
				assert.Equal(t, "ops-mgmt", inv.Directors[0].Name)
			}
		})
	}
}
