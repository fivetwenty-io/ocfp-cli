//go:build unix

package workerunit

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

func TestPrepare_Fresh(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	out, err := h.host.Prepare(context.Background())
	require.NoError(t, err)
	assert.True(t, out.Signed)
	assert.Equal(t, testBloc, out.Bloc)
	assert.True(t, strings.HasPrefix(out.Fingerprint, enroll.FingerprintPrefix))
	assert.NotEmpty(t, out.Confirmation)
	assert.Contains(t, out.Link, "/#/blocs/"+testBloc+"/workers?expect=")
	assert.Equal(t, []string{"useradd " + ServiceUser, "sign ssh_host_ed25519_key"}, h.sys.callList())

	for _, name := range []string{workerSeedFile, installSeedFile, attestationFile, signatureFile} {
		assert.Equal(t, os.FileMode(0o600), h.mode(PendingDir+"/"+name).Perm(), name)
	}

	assert.Equal(t, os.FileMode(0o700), h.mode(PendingDir).Perm())
	assert.Equal(t, os.FileMode(0o644), h.mode(StateDir+"/"+attestationFile).Perm())
	assert.Equal(t, os.FileMode(0o644), h.mode(StateDir+"/"+signatureFile).Perm())
	assert.Equal(t, os.FileMode(0o600), h.mode(StateDir+"/"+installSeedFile).Perm())
	assert.True(t, h.mode(enroll.TrustDir).IsDir())

	att := h.read(StateDir + "/" + attestationFile)
	assert.Equal(t, h.read(PendingDir+"/"+attestationFile), att)
	assert.Equal(t, h.read(PendingDir+"/"+installSeedFile), h.read(StateDir+"/"+installSeedFile))
	assert.False(t, h.exists(StateDir+"/"+workerSeedFile), "the worker key's seed never leaves the root-only directory")

	req := enroll.Request{Attestation: att, Signature: string(h.read(StateDir + "/" + signatureFile))}
	a, err := enroll.ParseAttestation(att)
	require.NoError(t, err)
	require.NoError(t, enroll.VerifyRequest(req, a))
	assert.Equal(t, req.ID(), out.RequestID)
	assert.Equal(t, testBloc, a.Bloc)
	assert.Equal(t, "acme", a.Org)
	assert.True(t, seedNames(h.read(PendingDir+"/"+workerSeedFile), a.WorkerKey))
	assert.True(t, seedNames(h.read(PendingDir+"/"+installSeedFile), a.InstallKey))
	assert.NotEqual(t, a.WorkerKey, a.InstallKey)
}

func TestPrepare_RerunKeepsTheRequest(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	first, err := h.host.Prepare(context.Background())
	require.NoError(t, err)

	// The service's copies go missing or stale, and prepare puts them
	// back from the root-only originals without signing again.
	require.NoError(t, os.Remove(h.path(StateDir+"/"+attestationFile)))
	h.write(StateDir+"/"+installSeedFile, "stale", 0o600)

	again, err := h.host.Prepare(context.Background())
	require.NoError(t, err)
	assert.False(t, again.Signed)
	assert.Equal(t, first.RequestID, again.RequestID)
	assert.Equal(t, 1, h.sys.signs)
	assert.Equal(t, h.read(PendingDir+"/"+attestationFile), h.read(StateDir+"/"+attestationFile))
	assert.Equal(t, h.read(PendingDir+"/"+installSeedFile), h.read(StateDir+"/"+installSeedFile))
}

func TestPrepare_SignsAgainWhenAnInputChanges(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	first, err := h.host.Prepare(context.Background())
	require.NoError(t, err)

	h.sys.hostKey = seededKey(9)
	h.write(HostPublicKeyPath, keyLineOf(t, h.sys.hostKey)+"\n", 0o644)

	again, err := h.host.Prepare(context.Background())
	require.NoError(t, err)
	assert.True(t, again.Signed)
	assert.NotEqual(t, first.RequestID, again.RequestID)
	assert.NotEqual(t, first.Fingerprint, again.Fingerprint)
}

func TestPrepare_RefusesABadSignature(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.write(HostPublicKeyPath, keyLineOf(t, seededKey(3))+"\n", 0o644)

	_, err := h.host.Prepare(context.Background())
	require.Error(t, err)
	assert.False(t, h.exists(PendingDir+"/"+attestationFile), "a signature that doesn't verify writes nothing")
}

// Each break of the file rules in the service's state directory makes
// prepare refuse with a log line that names the path, and leaves the
// file in place.
func TestPrepare_RefusesPlantedFiles(t *testing.T) {
	t.Parallel()

	for _, name := range []string{attestationFile, signatureFile, installSeedFile} {
		for _, kind := range plantKinds {
			t.Run(name+"/"+kind, func(t *testing.T) {
				t.Parallel()

				h := newHarness(t)
				_, err := h.host.Prepare(context.Background())
				require.NoError(t, err)

				abs := StateDir + "/" + name
				still := h.plant(kind, abs)

				_, err = h.host.Prepare(context.Background())
				h.requireRefused(err, abs)
				still()
			})
		}
	}
}

func TestPrepare_RefusesABadEnrollmentFile(t *testing.T) {
	t.Parallel()

	cases := map[string]func(h *harness){
		"group writable": func(h *harness) { h.write(EnrollmentPath, testAddressRaw(t), 0o664) },
		"not https":      func(h *harness) { h.write(EnrollmentPath, "http://example.com/x", 0o644) },
		"oversize":       func(h *harness) { h.write(EnrollmentPath, "https://"+strings.Repeat("a", 3<<10), 0o644) },
		"foreign owner":  func(h *harness) { h.ownedByOther(EnrollmentPath) },
		"bad bloc":       func(h *harness) { h.write(BlocPath, "../etc", 0o644) },
	}

	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			set(h)

			_, err := h.host.Prepare(context.Background())
			require.Error(t, err)
			assert.False(t, h.exists(PendingDir), "a refused input creates nothing")
		})
	}
}

func TestPrepare_NotConfigured(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	require.NoError(t, os.Remove(h.path(EnrollmentPath)))

	_, err := h.host.Prepare(context.Background())
	require.ErrorIs(t, err, ErrNotConfigured)
}
