//go:build unix

package bastion

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cryptossh "golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// bastionSystem stands in for a bastion's tools. It signs with a host key
// of its own and records what it was told to run.
type bastionSystem struct {
	key   ed25519.PrivateKey
	calls []string
}

func (s *bastionSystem) LookupUser(string) (int, int, bool, error) {
	return os.Getuid(), os.Getgid(), true, nil
}

func (s *bastionSystem) AddServiceUser(context.Context, string) error { return nil }
func (s *bastionSystem) DeleteUser(context.Context, string) error     { return nil }

func (s *bastionSystem) Systemctl(_ context.Context, args ...string) error {
	s.calls = append(s.calls, strings.Join(args, " "))

	return nil
}

func (s *bastionSystem) Invocation(context.Context, string) (string, error) { return "", nil }

func (s *bastionSystem) SignWithHostKey(_ context.Context, _, namespace string, msg []byte) ([]byte, error) {
	return sigchain.Sign(s.key, namespace, msg)
}

// installedBastion is a temporary bastion whose bloc worker is installed,
// with the files that the install job leaves.
func installedBastion(t *testing.T, address string) (workerunit.Host, *bastionSystem, func(abs, body string, mode os.FileMode)) {
	t.Helper()

	sys := &bastionSystem{key: ed25519.NewKeyFromSeed([]byte(strings.Repeat("k", ed25519.SeedSize)))}
	host := workerunit.Host{
		Layout: workerunit.Layout{Root: t.TempDir()}, Sys: sys, Log: io.Discard,
		Rules:   workerunit.Rules{Owner: workerunit.StatOwner, Log: io.Discard},
		RootUID: os.Getuid(), RootGID: os.Getgid(),
	}

	put := func(abs, body string, mode os.FileMode) {
		t.Helper()

		p := host.Layout.P(abs)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), mode))
		require.NoError(t, os.Chmod(p, mode))
	}

	pub, err := cryptossh.NewPublicKey(sys.key.Public())
	require.NoError(t, err)

	floors, err := enroll.EncodeFloors(enroll.Floors{Minimum: "1.2.0", Installed: "1.4.0"})
	require.NoError(t, err)

	put(workerunit.HostPublicKeyPath, string(cryptossh.MarshalAuthorizedKey(pub)), 0o644)
	put(workerunit.BlocPath, workerBloc+"\n", 0o644)
	put(workerunit.EnrollmentPath, address+"\n", 0o644)
	put(workerunit.InstallStatusPath, `{"attempt":"1","done":true,"at":"2026-12-01T12:00:00Z"}`, 0o644)
	put(enroll.TrustDir+"/"+enroll.FloorsFile, string(floors), 0o644)
	put(workerunit.BinaryPath, "the installed bloc worker\n", 0o755)

	dir, err := workerunit.Dir(workerBloc)
	require.NoError(t, err)

	put(dir+"/credentials", "the worker's credential\n", 0o600)
	require.NoError(t, os.Chmod(host.Layout.P(dir), 0o700))

	// The worker's directory is the operator's, and no job runs as root. A
	// test that runs as root therefore gives it to another user.
	if os.Getuid() == 0 {
		for _, p := range []string{dir, dir + "/credentials"} {
			require.NoError(t, os.Chown(host.Layout.P(p), notRoot, notRoot))
		}
	}

	return host, sys, put
}

// notRoot is the uid and gid of nobody on Linux.
const notRoot = 65534

// A person removed an installed worker in the bloc's workers panel, and
// somebody runs init again. Init reaches the real prepare, which leaves the
// worker alone, and says how to go on. A new request is refused there as
// well. Once the worker is retired, the same init enrolls the bastion anew.
func TestEnrollWorker_AnInstalledWorkerThatWasRemoved(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	address := testEnrollment(t)
	host, sys, put := installedBastion(t, address)

	h := newWorkerHarness(t, workerProbe(true), false).withAddress(address)
	h.mock.enroll = func() string {
		// The bootstrap's script puts the uploaded address in place first.
		last := h.mock.transfers[len(h.mock.transfers)-1]
		put(workerunit.EnrollmentPath, string(last.body), 0o644)

		shown, err := host.SetupShown(ctx, true)
		require.NoError(t, err)

		b, err := json.Marshal(shown)
		require.NoError(t, err)

		return string(b)
	}

	require.NoError(t, h.m.installWorkerService(ctx))
	assert.Empty(t, sys.calls, "init starts and stops nothing beside an installed worker")

	said := h.out.String()
	assert.Contains(t, said, "The bloc worker 1.4.0 is installed")

	for _, want := range []string{"removed", "'sudo ocfp worker retire'", "the bloc's Workers tab"} {
		i := strings.Index(said, want)
		require.GreaterOrEqual(t, i, 0, want)

		said = said[i:]
	}

	_, err := host.SetupAnew(ctx, func(string) { t.Error("a refusal drops no request") })
	require.ErrorIs(t, err, workerunit.ErrWorkerInstalled)
	assert.Empty(t, sys.calls)

	_, err = host.Retire(ctx)
	require.NoError(t, err)

	h.out.Reset()
	require.NoError(t, h.m.installWorkerService(ctx))
	assert.Contains(t, h.out.String(), "Approve it at:")

	shown, err := workerunit.Show(host.Layout)
	require.NoError(t, err)
	assert.Empty(t, shown.Installed)
	assert.NotEmpty(t, shown.RequestID)
	assert.Contains(t, sys.calls, "restart "+workerunit.EnrollUnit)
}
