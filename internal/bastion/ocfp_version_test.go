package bastion

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ocfpversion "github.com/fivetwenty-io/ocfp-cli/internal/version"
)

// stampVersion makes this test's ocfp the given version. A test that calls
// it can't run in parallel.
func stampVersion(t *testing.T, version string) {
	t.Helper()

	old := ocfpversion.Version
	ocfpversion.Version = version

	t.Cleanup(func() { ocfpversion.Version = old })
}

func releaseSource(t *testing.T) {
	t.Helper()
	t.Setenv("OCFP_CLI_SOURCE", "")
	t.Setenv("OCFP_BINARY_PATH", "")
	t.Setenv("OCFP_CLI_VERSION", "")
}

func printing(line string) func(string) string {
	return func(cmd string) string {
		if strings.Contains(cmd, `"vault" "populate"`) {
			return "[INFO] some output\n" + line + "\nsecret/config/lab wrote things\n"
		}

		return ""
	}
}

func TestRunVaultPopulate_SaysWhenAnotherVersionRan(t *testing.T) {
	const (
		again    = "'ocfp init bastion --bloc " + workerBloc + " --ocfp'"
		populate = "'ocfp vault populate --bloc " + workerBloc + "' on the bastion.\n"
		older    = "The bastion's ocfp is 0.8.2, and the one running init is 0.9.9. " +
			"Vault populate ran with the bastion's, so it wrote only what 0.8.2 knows. "
		skipped = "The bastion has no ocfp, so init skipped vault populate, and vault may lack what it writes. "
	)

	tests := []struct {
		name, own, pin, line, want string
	}{
		{"the same version", "v0.9.9", "", "ocfp-version: 0.9.9 installed", ""},
		{"nothing ran", "0.9.9", "", "", ""},
		{"an older one", "0.9.9", "", "ocfp-version: 0.8.2 installed", older + "Run " + again + ", and then run " + populate},
		{"the pinned one", "0.9.9", "v0.8.2", "ocfp-version: 0.8.2 installed", older +
			"bastion.ocfpCli.version pins 0.8.2, so change it or leave it unset, run " + again + ", and then run " + populate},
		{"a pin that names this version", "0.9.9", "0.9.9", "ocfp-version: 0.8.2 installed", older + "Run " + again + ", and then run " + populate},
		{"a pin that asks for the latest", "0.9.9", "latest", "ocfp-version: 0.8.2 installed", older +
			"Run " + again + " to install the latest release, and then run " + populate},
		{"an init that is no release build", "v0.9.9-3-gabc1234", "", "ocfp-version: 0.8.2 installed",
			"The bastion's ocfp is 0.8.2, and the one running init is 0.9.9-3-gabc1234. " +
				"Vault populate ran with the bastion's, so it wrote only what 0.8.2 knows. " +
				"Run " + again + " to install the latest release, and then run " + populate},
		{"a copy in the home directory", "0.9.9", "0.8.2", "ocfp-version: 0.8.2 home", older +
			"That ocfp is a copy in the login's home directory, which init finds before the installed one. " +
			"Move the copy away, and then run " + populate},
		{"no ocfp to run", "0.9.9", "", "ocfp-version: none", skipped + "Run " + again + ", and then run " + populate},
		{"no ocfp and a pin", "0.9.9", "0.8.2", "ocfp-version: none", skipped + "Run " + again + ", and then run " + populate},
		{"no ocfp and the latest", "0.9.9", "latest", "ocfp-version: none", skipped +
			"Run " + again + " to install the latest release, and then run " + populate},
		{"a version it can't read", "0.9.9", "", "ocfp-version: unknown installed",
			"Init couldn't read the version of the bastion's ocfp, and the one running init is 0.9.9. " +
				"Vault populate ran with the bastion's, so it wrote only what that one knows. " +
				"Run " + again + ", and then run " + populate},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			releaseSource(t)
			stampVersion(t, tt.own)

			m, _, out := busyManager(printing(tt.line))
			m.config.Bastion.OCFPCLI.Version = tt.pin

			require.NoError(t, m.runVaultPopulate(context.Background()))
			assert.Equal(t, tt.want, out.String())
		})
	}
}

// A populate that fails still ends the init with its own error.
func TestRunVaultPopulate_AFailureComesBack(t *testing.T) {
	releaseSource(t)

	mock := &dropInMockSSHClient{installErr: errors.New("exit status 1")}

	require.Error(t, dropInManager("pve", mock, false).runVaultPopulate(context.Background()))
}

// Both scripts that make the repositories say when no ocfp could check the
// files, and init passes it on.
func TestDeploymentRepos_SaysWhenNoOCFPCanCheckTheFiles(t *testing.T) {
	const (
		again  = "'ocfp init bastion --bloc " + workerBloc + " --ocfp'"
		first  = "Some deployment directories on the bastion aren't git repositories, so the environment file editor can't save files in them. "
		lacks  = first + "Init left them as they are, because the bastion's ocfp couldn't check their files for secrets. "
		rerun  = ", and then run init again.\n"
		pinned = "bastion.ocfpCli.version pins 0.8.2, so change it or leave it unset, run "
	)

	tests := []struct {
		name, pin, line, want string
	}{
		{"nothing to say", "", "", ""},
		{"an ocfp that can't", "", "ocfp-envfiles: installed", lacks + "Run " + again + rerun},
		{"a pinned one", "0.8.2", "ocfp-envfiles: installed", lacks + pinned + again + rerun},
		{"a copy in the home directory", "", "ocfp-envfiles: home", lacks +
			"That ocfp is a copy in the login's home directory, which init finds before the installed one. Move the copy away" + rerun},
		{"no ocfp", "", "ocfp-envfiles: none", first +
			"Init left them as they are, because the bastion has no ocfp to check their files for secrets. Run " + again + rerun},
		{"no ocfp and a pin", "0.8.2", "ocfp-envfiles: none", first +
			"Init left them as they are, because the bastion has no ocfp to check their files for secrets. Run " + again + rerun},
	}

	for _, tt := range tests {
		for name, run := range map[string]func(*Manager) error{
			"configure":  func(m *Manager) error { return m.runOCFPConfigure(context.Background()) },
			"every init": func(m *Manager) error { m.syncDeploymentRepos(context.Background()); return nil },
		} {
			t.Run(tt.name+", "+name, func(t *testing.T) {
				releaseSource(t)
				stampVersion(t, "0.9.9")

				m, _, out := busyManager(func(cmd string) string {
					if strings.Contains(cmd, "ocfp_init_deployment_repo") {
						return "[INFO] some output\n" + tt.line + "\n"
					}

					return ""
				})
				m.config.Bastion.OCFPCLI.Version = tt.pin

				require.NoError(t, run(m))
				assert.Equal(t, tt.want, out.String())
			})
		}
	}
}
