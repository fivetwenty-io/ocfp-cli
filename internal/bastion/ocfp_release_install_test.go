package bastion

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// stubLatestOCFPRelease is the version stubOCFPRelease resolves an empty
// version to, as the latest release.
const stubLatestOCFPRelease = "9.9.0"

// stubOCFPRelease stands in for a release whose signature set verified,
// so tests of the install path reach the bastion script without a
// release signing root built in.
func stubOCFPRelease(_ context.Context, version string) (releaseverify.Verified, error) {
	if version == "" {
		version = stubLatestOCFPRelease
	}

	assets := map[string]string{}
	for i, arch := range releaseverify.LinuxArches() {
		assets[releaseverify.LinuxTarball(version, arch)] = strings.Repeat(string(rune('a'+i)), 64)
	}

	return releaseverify.Verified{Version: version, Statement: sigchain.Statement{Serial: 1}, Assets: assets}, nil
}

func releaseInstallManager(dryRun bool) (*Manager, *ocfpCLIMockSSHClient, *observer.ObservedLogs) {
	core, logs := observer.New(zap.InfoLevel)
	mock := &ocfpCLIMockSSHClient{}

	return &Manager{
		config:    newBaseConfig("test", "pve"),
		options:   &ProvisioningOptions{DryRun: dryRun},
		sshClient: mock,
		log:       zap.New(core).Sugar(),
	}, mock, logs
}

// With the resolver left nil, a release-source install takes the real
// path and verifies against the roots built into this binary. With none
// built in, it refuses with the root-missing code and its reason, and no
// command reaches the bastion, so it never falls back to an install the
// bastion checks against its own SHA256SUMS.
func TestInstallOCFPReleaseNilResolverRefusesWithoutABuiltInRoot(t *testing.T) {
	trust, err := sigchain.Embedded()
	if err != nil {
		t.Fatal(err)
	}

	if len(trust.Roots) != 0 {
		t.Skip("this build has a release signing root built in, so the no-root refusal cannot occur")
	}

	for _, version := range []string{"", "0.7.0"} {
		m, mock, _ := releaseInstallManager(false)

		err := m.installOCFPRelease(context.Background(), version, false)
		if sigchain.CodeOf(err) != releaseverify.CodeRootMissing {
			t.Fatalf("version %q: %v", version, err)
		}

		if !strings.Contains(err.Error(), releaseverify.CodeRootMissing) || !strings.Contains(err.Error(), releaseverify.Reason(err)) {
			t.Errorf("version %q: the error lacks the code or the reason: %v", version, err)
		}

		if len(mock.commands) != 0 {
			t.Errorf("version %q: commands reached the bastion: %v", version, mock.commands)
		}
	}
}

// A resolver error stops the install before any command reaches the
// bastion, and the error carries the code and the operator's reason.
func TestInstallOCFPReleaseStopsOnAResolverError(t *testing.T) {
	expired := &sigchain.Error{
		Code: sigchain.CodeSignatureExpired, Detail: "the signing key's window has ended",
		NotAfter: time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC), Clock: time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
	}

	for name, resolveErr := range map[string]error{
		"an expired signature":   expired,
		"an incomplete set":      &sigchain.Error{Code: releaseverify.CodeSetIncomplete, Detail: "v0.6.0 lacks ocfp-release-signing-key.json"},
		"a failure with no code": errors.New("network unreachable"),
	} {
		t.Run(name, func(t *testing.T) {
			m, mock, _ := releaseInstallManager(false)

			var asked []string

			m.resolveOCFPRelease = func(_ context.Context, version string) (releaseverify.Verified, error) {
				asked = append(asked, version)

				return releaseverify.Verified{}, resolveErr
			}

			err := m.installOCFPRelease(context.Background(), "0.7.0", false)
			if !errors.Is(err, resolveErr) {
				t.Fatalf("installOCFPRelease: %v", err)
			}

			if len(asked) != 1 || asked[0] != "0.7.0" {
				t.Errorf("the resolver was asked for %v", asked)
			}

			if len(mock.commands) != 0 {
				t.Errorf("commands reached the bastion: %v", mock.commands)
			}

			if code := sigchain.CodeOf(resolveErr); code != "" &&
				(!strings.Contains(err.Error(), code) || !strings.Contains(err.Error(), releaseverify.Reason(resolveErr))) {
				t.Errorf("the error lacks the code or the reason: %v", err)
			}
		})
	}
}

// A verified release reaches the bastion as a script that carries the
// verified version and each verified digest.
func TestInstallOCFPReleaseSendsTheVerifiedDigests(t *testing.T) {
	m, mock, _ := releaseInstallManager(false)
	m.resolveOCFPRelease = stubOCFPRelease

	if err := m.installOCFPRelease(context.Background(), "", false); err != nil {
		t.Fatalf("installOCFPRelease: %v", err)
	}

	if len(mock.commands) != 1 {
		t.Fatalf("want one command, got %d", len(mock.commands))
	}

	v, err := stubOCFPRelease(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}

	script := mock.commands[0]
	if !strings.Contains(script, stubLatestOCFPRelease) {
		t.Error("the script does not carry the resolved version")
	}

	for _, digest := range v.LinuxTarballDigests() {
		if !strings.Contains(script, digest) {
			t.Errorf("the script lacks the verified digest %s", digest)
		}
	}
}

// A dry run reads nothing from the network and runs nothing on the
// bastion, so it reports that a real run verifies the release first.
func TestInstallOCFPReleaseDryRunVerifiesNothing(t *testing.T) {
	m, mock, logs := releaseInstallManager(true)
	m.resolveOCFPRelease = func(context.Context, string) (releaseverify.Verified, error) {
		t.Error("a dry run resolved the release")

		return releaseverify.Verified{}, errors.New("unreachable")
	}

	if err := m.installOCFPRelease(context.Background(), "0.7.0", false); err != nil {
		t.Fatalf("dry run: %v", err)
	}

	if len(mock.commands) != 0 {
		t.Errorf("a dry run sent commands: %v", mock.commands)
	}

	if logs.FilterMessageSnippet("verifies the release's signature set").Len() == 0 {
		t.Errorf("the dry run did not say a real run verifies the release: %v", logs.All())
	}
}
