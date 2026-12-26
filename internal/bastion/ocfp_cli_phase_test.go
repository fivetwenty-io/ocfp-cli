package bastion

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// ocfpCLIMockSSHClient records executed commands and transferred files so the
// phase test can tell a release download apart from a local upload.
// binaryPresent answers the phase's "is an ocfp already installed" probe.
type ocfpCLIMockSSHClient struct {
	commands      []string
	transfers     []string
	binaryPresent bool
	// answer returns what a command prints. It is nil when none prints
	// anything.
	answer func(cmd string) string
	// remotes are the paths the files were transferred to.
	remotes []string
}

func (c *ocfpCLIMockSSHClient) Connect(_ context.Context) error { return nil }

func (c *ocfpCLIMockSSHClient) TransferFile(_ context.Context, local, remote string, _ ssh.TransferOptions) error {
	c.transfers = append(c.transfers, local)
	c.remotes = append(c.remotes, remote)

	return nil
}

func (c *ocfpCLIMockSSHClient) ExecuteCommand(_ context.Context, cmd string) (*ssh.CommandResult, error) {
	c.commands = append(c.commands, cmd)

	if strings.HasPrefix(cmd, "test -x ") && c.binaryPresent {
		return &ssh.CommandResult{ExitCode: 0, Stdout: "present\n"}, nil
	}

	if c.answer != nil {
		return &ssh.CommandResult{ExitCode: 0, Stdout: c.answer(cmd)}, nil
	}

	return &ssh.CommandResult{ExitCode: 0}, nil
}

func (c *ocfpCLIMockSSHClient) CreateTunnel(_ context.Context, _, _ int) error { return nil }

func (c *ocfpCLIMockSSHClient) Close() error { return nil }

func newOCFPCLIManager(cfg *config.Config, mock *ocfpCLIMockSSHClient) *Manager {
	m := newMinimalManager(cfg)
	m.sshClient = mock
	m.options = &ProvisioningOptions{}
	m.resolveOCFPRelease = stubOCFPRelease

	return m
}

func TestSetupOCFPCLI_ReleaseModeRunsDownloadScript(t *testing.T) {
	t.Setenv("OCFP_CLI_SOURCE", "")
	t.Setenv("OCFP_BINARY_PATH", "")
	t.Setenv("OCFP_CLI_VERSION", "0.1.0")

	mock := &ocfpCLIMockSSHClient{}
	m := newOCFPCLIManager(newBaseConfig("bloc1", "aws"), mock)

	if err := m.setupOCFPCLI(context.Background()); err != nil {
		t.Fatalf("setupOCFPCLI: %v", err)
	}

	if len(mock.transfers) != 0 {
		t.Errorf("release mode must not scp anything, transferred %v", mock.transfers)
	}

	joined := strings.Join(mock.commands, "\n")
	if !strings.Contains(joined, "github.com/fivetwenty-io/ocfp-cli/releases/download/") {
		t.Errorf("release mode should run the release download script, commands were:\n%s", joined)
	}

	if !strings.Contains(joined, "0.1.0") {
		t.Errorf("release script should carry the pinned version 0.1.0, commands were:\n%s", joined)
	}

	if !strings.Contains(joined, "completion bash") {
		t.Errorf("a successful install should be followed by the completions script, commands were:\n%s", joined)
	}
}

// TestSetupOCFPCLI_DefaultVersionFromDevBuildIsLatest runs the real default
// path: tests are not stamped, so version.Version is "dev" and the install
// must resolve the latest release rather than fail or fetch v-dev. The
// workstation resolves and verifies it, so the bastion script carries the
// resolved version and never looks up the latest release itself.
func TestSetupOCFPCLI_DefaultVersionFromDevBuildIsLatest(t *testing.T) {
	t.Setenv("OCFP_CLI_SOURCE", "")
	t.Setenv("OCFP_BINARY_PATH", "")
	t.Setenv("OCFP_CLI_VERSION", "")

	mock := &ocfpCLIMockSSHClient{}
	m := newOCFPCLIManager(newBaseConfig("bloc1", "aws"), mock)

	if err := m.setupOCFPCLI(context.Background()); err != nil {
		t.Fatalf("setupOCFPCLI: %v", err)
	}

	joined := strings.Join(mock.commands, "\n")
	if !strings.Contains(joined, stubLatestOCFPRelease) {
		t.Errorf("a dev operator build should install the resolved latest release, commands were:\n%s", joined)
	}

	if strings.Contains(joined, "releases/latest") {
		t.Errorf("the bastion must not look up the latest release itself, commands were:\n%s", joined)
	}

	if strings.Contains(joined, "download/vdev/") {
		t.Errorf("the literal dev version must never reach the download URL, commands were:\n%s", joined)
	}
}

func TestSetupOCFPCLI_StaleBinaryPathStillInstallsRelease(t *testing.T) {
	t.Setenv("OCFP_CLI_SOURCE", "")
	t.Setenv("OCFP_BINARY_PATH", filepath.Join(t.TempDir(), "gone"))
	t.Setenv("OCFP_CLI_VERSION", "0.1.0")

	mock := &ocfpCLIMockSSHClient{}
	m := newOCFPCLIManager(newBaseConfig("bloc1", "aws"), mock)

	if err := m.setupOCFPCLI(context.Background()); err != nil {
		t.Fatalf("setupOCFPCLI: %v", err)
	}

	if !strings.Contains(strings.Join(mock.commands, "\n"), "releases/download") {
		t.Error("a stale OCFP_BINARY_PATH must not silently switch to the local source")
	}
}

// TestSetupOCFPCLI_DirectoryBinaryPathStillInstallsRelease covers a path that
// exists but is not a regular file, which used to select the local source and
// then fail on the checksum instead of falling through to the release.
func TestSetupOCFPCLI_DirectoryBinaryPathStillInstallsRelease(t *testing.T) {
	t.Setenv("OCFP_CLI_SOURCE", "")
	t.Setenv("OCFP_BINARY_PATH", t.TempDir())
	t.Setenv("OCFP_CLI_VERSION", "0.1.0")

	mock := &ocfpCLIMockSSHClient{}
	m := newOCFPCLIManager(newBaseConfig("bloc1", "aws"), mock)

	if err := m.setupOCFPCLI(context.Background()); err != nil {
		t.Fatalf("setupOCFPCLI: %v", err)
	}

	if !strings.Contains(strings.Join(mock.commands, "\n"), "releases/download") {
		t.Error("a directory OCFP_BINARY_PATH must not select the local source")
	}
}

func TestSetupOCFPCLI_ForceReachesTheScript(t *testing.T) {
	t.Setenv("OCFP_CLI_SOURCE", "")
	t.Setenv("OCFP_BINARY_PATH", "")
	t.Setenv("OCFP_CLI_VERSION", "0.1.0")

	mock := &ocfpCLIMockSSHClient{}
	m := newOCFPCLIManager(newBaseConfig("bloc1", "aws"), mock)
	m.options.Force = true

	if err := m.setupOCFPCLI(context.Background()); err != nil {
		t.Fatalf("setupOCFPCLI: %v", err)
	}

	if !strings.Contains(strings.Join(mock.commands, "\n"), "Forcing reinstall") {
		t.Error("--force must reach the generated release script")
	}
}

// TestSetupOCFPCLI_FullInitFailsWhenNothingIsInstalled pins that a failed
// install is only tolerated when the bastion already has an ocfp. Otherwise
// later phases would silently skip vault populate and configure.
func TestSetupOCFPCLI_FullInitFailsWhenNothingIsInstalled(t *testing.T) {
	t.Setenv("OCFP_CLI_SOURCE", "local")
	t.Setenv("OCFP_BINARY_PATH", "")
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())

	mock := &ocfpCLIMockSSHClient{binaryPresent: false}
	m := newOCFPCLIManager(newBaseConfig("bloc1", "aws"), mock)

	if err := m.setupOCFPCLI(context.Background()); err == nil {
		t.Fatal("full init must fail when the install fails and no ocfp exists on the bastion")
	}
}

func TestSetupOCFPCLI_LocalModeWithoutBinaryWarnsInFullInit(t *testing.T) {
	t.Setenv("OCFP_CLI_SOURCE", "local")
	t.Setenv("OCFP_BINARY_PATH", "")
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())

	mock := &ocfpCLIMockSSHClient{binaryPresent: true}
	m := newOCFPCLIManager(newBaseConfig("bloc1", "aws"), mock)

	if err := m.setupOCFPCLI(context.Background()); err != nil {
		t.Fatalf("full init should warn and continue when the local binary is missing but the bastion has one, got %v", err)
	}

	joined := strings.Join(mock.commands, "\n")
	if strings.Contains(joined, "releases/download") {
		t.Errorf("local mode must not download a release, commands were:\n%s", joined)
	}

	if strings.Contains(joined, "completion bash") {
		t.Errorf("completions must not run when no binary was installed, commands were:\n%s", joined)
	}
}

func TestSetupOCFPCLI_LocalModeWithoutBinaryFailsInOCFPOnly(t *testing.T) {
	t.Setenv("OCFP_CLI_SOURCE", "local")
	t.Setenv("OCFP_BINARY_PATH", "")
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())

	mock := &ocfpCLIMockSSHClient{}
	m := newOCFPCLIManager(newBaseConfig("bloc1", "aws"), mock)
	m.options.OCFPOnly = true

	if err := m.setupOCFPCLI(context.Background()); err == nil {
		t.Fatal("--ocfp mode must fail when the local binary is missing")
	}
}

func TestSetupOCFPCLI_InvalidSourceIsAlwaysFatal(t *testing.T) {
	t.Setenv("OCFP_CLI_SOURCE", "carrier-pigeon")

	mock := &ocfpCLIMockSSHClient{}
	m := newOCFPCLIManager(newBaseConfig("bloc1", "aws"), mock)

	if err := m.setupOCFPCLI(context.Background()); err == nil {
		t.Fatal("an unknown OCFP_CLI_SOURCE must fail rather than silently pick a mode")
	}

	if len(mock.commands) != 0 {
		t.Errorf("nothing should run on the bastion after a config error, ran %v", mock.commands)
	}
}

// trustManager returns a phase manager whose bloc sets trust, with a
// bastion that already has an ocfp, so a swallowed refusal would pass.
func trustManager(t *testing.T, trust string) (*Manager, *ocfpCLIMockSSHClient) {
	t.Helper()

	cfg := newBaseConfig("bloc1", "aws")
	cfg.Bastion.OCFPCLI.Trust = trust

	mock := &ocfpCLIMockSSHClient{binaryPresent: true}

	return newOCFPCLIManager(cfg, mock), mock
}

// TestSetupOCFPCLI_RefusesABinaryWhoseTrustDiffers checks both pairings
// that must never reach the bastion, in a full init where the bastion
// already has an ocfp, so the refusal is fatal rather than a warning.
func TestSetupOCFPCLI_RefusesABinaryWhoseTrustDiffers(t *testing.T) {
	cases := []struct {
		name   string
		trust  string
		tagged bool
	}{
		{"a test-root binary for a release bloc", "", true},
		{"a shipped binary for a test bloc", "test", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := buildProbeBinary(t, tc.tagged, "")
			t.Setenv("OCFP_CLI_SOURCE", "local")
			t.Setenv("OCFP_BINARY_PATH", bin)

			m, mock := trustManager(t, tc.trust)

			err := m.setupOCFPCLI(context.Background())
			if code := sigchain.CodeOf(err); code != CodeOCFPCLITrustMismatch {
				t.Fatalf("code = %q, want %q (%v)", code, CodeOCFPCLITrustMismatch, err)
			}

			if !strings.Contains(err.Error(), bin) || !strings.Contains(err.Error(), "make build-lab") {
				t.Errorf("the refusal must name the binary and make build-lab, got %v", err)
			}

			if len(mock.transfers) != 0 {
				t.Errorf("a refused binary must never be uploaded, transferred %v", mock.transfers)
			}
		})
	}
}

// TestSetupOCFPCLI_RefusesABinaryWithNoBuildInfo checks that the refusal
// of a file whose roots can't be read is fatal too.
func TestSetupOCFPCLI_RefusesABinaryWithNoBuildInfo(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "ocfp-linux-amd64")
	if err := os.WriteFile(bin, []byte("not a Go binary"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("OCFP_CLI_SOURCE", "local")
	t.Setenv("OCFP_BINARY_PATH", bin)

	m, mock := trustManager(t, "")

	err := m.setupOCFPCLI(context.Background())
	if code := sigchain.CodeOf(err); code != CodeOCFPCLIBuildUnreadable {
		t.Fatalf("code = %q, want %q (%v)", code, CodeOCFPCLIBuildUnreadable, err)
	}

	if len(mock.transfers) != 0 {
		t.Errorf("a refused binary must never be uploaded, transferred %v", mock.transfers)
	}
}

func TestSetupOCFPCLI_UploadsABinaryWhoseTrustMatches(t *testing.T) {
	cases := []struct {
		name   string
		trust  string
		tagged bool
	}{
		{"a shipped binary for a release bloc", "release", false},
		{"a test-root binary for a test bloc", "test", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := buildProbeBinary(t, tc.tagged, "")
			t.Setenv("OCFP_CLI_SOURCE", "")
			t.Setenv("OCFP_BINARY_PATH", bin)

			m, mock := trustManager(t, tc.trust)

			if err := m.setupOCFPCLI(context.Background()); err != nil {
				t.Fatalf("setupOCFPCLI: %v", err)
			}

			if len(mock.transfers) != 1 || mock.transfers[0] != bin {
				t.Errorf("transfers = %v, want the one binary %s", mock.transfers, bin)
			}
		})
	}
}

// TestSetupOCFPCLI_BuildsAndUploadsTheLabBinary checks that a test bloc
// with no binary path gets the lab binary that the bloc build makes in the
// checkout, with no source setting at all.
func TestSetupOCFPCLI_BuildsAndUploadsTheLabBinary(t *testing.T) {
	lab := labCheckout(t)
	t.Setenv("OCFP_CLI_SOURCE", "")

	fresh := stampedLabBinary(t, labCommit)
	builds := useLabTools(t, labHead, nil, func(dir string) error {
		copyFile(t, fresh, filepath.Join(dir, "build", labBinaryName))

		return nil
	})

	m, mock := trustManager(t, "test")

	if err := m.setupOCFPCLI(context.Background()); err != nil {
		t.Fatalf("setupOCFPCLI: %v", err)
	}

	if *builds != 1 {
		t.Errorf("builds = %d, want 1", *builds)
	}

	if len(mock.transfers) != 1 || !strings.HasSuffix(mock.transfers[0], labBinaryName) {
		t.Errorf("transfers = %v, want the lab binary %s", mock.transfers, lab)
	}
}

// TestSetupOCFPCLI_RefusesATestBlocItCannotBuildFor checks that a full
// init stops when no checkout can build the lab binary, even though the
// bastion already has an ocfp it could keep.
func TestSetupOCFPCLI_RefusesATestBlocItCannotBuildFor(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OCFP_CLI_SOURCE", "")
	t.Setenv("OCFP_BINARY_PATH", "")

	m, mock := trustManager(t, "test")

	err := m.setupOCFPCLI(context.Background())
	if code := sigchain.CodeOf(err); code != CodeOCFPCLILabCheckoutMissing {
		t.Fatalf("code = %q, want %q (%v)", code, CodeOCFPCLILabCheckoutMissing, err)
	}

	if len(mock.transfers) != 0 {
		t.Errorf("nothing may be uploaded, transferred %v", mock.transfers)
	}
}

// TestWantedOCFP settles the ocfp the bloc build installs: a release names
// only the shipped roots, and a local binary names its trust and digest
// once its build matches the trust.
func TestWantedOCFP(t *testing.T) {
	t.Run("a release", func(t *testing.T) {
		t.Setenv("OCFP_CLI_SOURCE", "")
		t.Setenv("OCFP_BINARY_PATH", "")

		m, _ := trustManager(t, "")

		want, err := m.wantedOCFP(context.Background())
		if err != nil {
			t.Fatalf("wantedOCFP: %v", err)
		}

		if want != (ocfpWant{Roots: workerunit.SigningRootsShipped}) {
			t.Errorf("want = %+v, want only the shipped roots", want)
		}
	})

	t.Run("a local binary", func(t *testing.T) {
		bin := buildProbeBinary(t, false, "")
		t.Setenv("OCFP_CLI_SOURCE", "local")
		t.Setenv("OCFP_BINARY_PATH", bin)

		m, _ := trustManager(t, "")

		want, err := m.wantedOCFP(context.Background())
		if err != nil {
			t.Fatalf("wantedOCFP: %v", err)
		}

		digest, err := calculateFileSHA256(bin)
		if err != nil {
			t.Fatal(err)
		}

		if want != (ocfpWant{Roots: workerunit.SigningRootsShipped, Digest: digest}) {
			t.Errorf("want = %+v, want the shipped roots and digest %s", want, digest)
		}
	})

	t.Run("a lab binary", func(t *testing.T) {
		bin := buildProbeBinary(t, true, "")
		t.Setenv("OCFP_CLI_SOURCE", "")
		t.Setenv("OCFP_BINARY_PATH", bin)

		m, _ := trustManager(t, "test")

		want, err := m.wantedOCFP(context.Background())
		if err != nil {
			t.Fatalf("wantedOCFP: %v", err)
		}

		if want.Roots != workerunit.SigningRootsTest || want.Digest == "" {
			t.Errorf("want = %+v, want the test roots and a digest", want)
		}
	})

	t.Run("a binary whose trust differs", func(t *testing.T) {
		t.Setenv("OCFP_CLI_SOURCE", "")
		t.Setenv("OCFP_BINARY_PATH", buildProbeBinary(t, false, ""))

		m, _ := trustManager(t, "test")

		_, err := m.wantedOCFP(context.Background())
		if code := sigchain.CodeOf(err); code != CodeOCFPCLITrustMismatch {
			t.Fatalf("code = %q, want %q (%v)", code, CodeOCFPCLITrustMismatch, err)
		}
	})
}

// TestOCFPWantSettled pins that only a verified release may name no roots
// after an update.
func TestOCFPWantSettled(t *testing.T) {
	t.Parallel()

	release := ocfpWant{Roots: workerunit.SigningRootsShipped}
	lab := ocfpWant{Roots: workerunit.SigningRootsTest, Digest: workerDigest}

	if !release.settled(workerunit.OCFPState{Digest: otherDigest}) {
		t.Error("a release that predates the field is settled")
	}

	if release.settled(workerunit.OCFPState{SigningRoots: workerunit.SigningRootsTest}) {
		t.Error("a test-root ocfp never settles a release bloc")
	}

	if lab.settled(workerunit.OCFPState{Digest: workerDigest}) {
		t.Error("a lab bloc needs its ocfp to name the test roots")
	}

	if !lab.settled(workerunit.OCFPState{SigningRoots: workerunit.SigningRootsTest, Digest: workerDigest}) {
		t.Error("the lab binary the bloc build installs is settled")
	}
}
