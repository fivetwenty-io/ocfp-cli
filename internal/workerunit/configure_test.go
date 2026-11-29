//go:build unix

package workerunit

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAwait_KeepsTheRouteAndStartsTheService(t *testing.T) {
	t.Parallel()

	h, ca, _ := awaitRig(t)

	assert.Equal(t, os.FileMode(0o700), h.mode(AwaitRootDir).Perm())
	assert.Equal(t, os.FileMode(0o700), h.mode(AwaitDir).Perm())

	for _, f := range []struct {
		abs  string
		want string
	}{
		{AwaitRootDir + "/" + awaitURLFile, testRoute + "\n"},
		{AwaitRootDir + "/" + caFile, string(ca)},
		{AwaitDir + "/" + awaitURLFile, testRoute + "\n"},
		{AwaitDir + "/" + awaitTokenFile, testToken + "\n"},
		{AwaitDir + "/" + caFile, string(ca)},
	} {
		assert.Equal(t, f.want, string(h.read(f.abs)), f.abs)
		assert.Equal(t, os.FileMode(0o600), h.mode(f.abs).Perm(), f.abs)
	}

	assert.False(t, h.exists(AwaitRootDir+"/"+awaitTokenFile), "root keeps no copy of the token")

	for _, u := range enrollUnits {
		assert.Equal(t, u.text, string(h.read(unitsDir+"/"+u.name)), u.name)
	}

	calls := h.sys.callList()
	assert.Contains(t, calls, "systemctl enable --now "+ConfigurePathUnit)
	assert.Contains(t, calls, "systemctl enable --now "+InstallPathUnit)
	assert.Contains(t, calls, "systemctl restart "+EnrollUnit)
}

func TestAwait_LeavesAConfiguredBastionAlone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	ca, _ := testCA(t, "deployment")

	out, err := h.host.Await(context.Background(), testRoute, testToken, ca)
	require.NoError(t, err)
	assert.True(t, out.Configured)
	assert.False(t, h.exists(AwaitRootDir))
	assert.False(t, h.exists(AwaitDir))
	assert.Empty(t, h.sys.callList())
}

func TestAwait_RefusesBadInputs(t *testing.T) {
	t.Parallel()

	ca, _ := testCA(t, "deployment")

	cases := map[string]struct {
		route, token string
		ca           []byte
	}{
		"http route":         {"http://console.example.com/x", testToken, ca},
		"route with a user":  {"https://u:p@console.example.com/x", testToken, ca},
		"empty token":        {testRoute, "", ca},
		"token with a space": {testRoute, "a b", ca},
		"no certificate":     {testRoute, testToken, []byte("not a certificate")},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			require.NoError(t, os.Remove(h.path(EnrollmentPath)))

			_, err := h.host.Await(context.Background(), tc.route, tc.token, tc.ca)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), testToken)
			assert.False(t, h.exists(AwaitDir))
		})
	}
}

// handAddress stands in for the service writing the address it got.
func handAddress(h *harness, address string) {
	h.t.Helper()

	h.write(AwaitDir+"/"+awaitAddrFile, address+"\n", 0o600)
	h.write(AwaitDir+"/"+readyFile, "1\n", 0o600)
}

func TestConfigureFromAwait_AdoptsTheAddress(t *testing.T) {
	t.Parallel()

	h, _, pin := awaitRig(t)
	address := addressWithPin(t, pin)
	handAddress(h, address)

	out, err := h.host.ConfigureFromAwait(context.Background())
	require.NoError(t, err)
	assert.True(t, out.Changed)
	assert.Equal(t, testBloc, out.Prepared.Bloc)

	assert.Equal(t, address+"\n", string(h.read(EnrollmentPath)))
	assert.Equal(t, os.FileMode(0o644), h.mode(EnrollmentPath).Perm())
	assert.True(t, h.exists(PendingDir+"/"+workerSeedFile), "configure prepared the request")
	assert.False(t, h.exists(AwaitRootDir))
	assert.False(t, h.exists(AwaitDir))
	assert.False(t, h.exists(unitsDir+"/"+ConfigurePathUnit))
	assert.False(t, h.exists(unitsDir+"/"+ConfigureServiceUnit))
	assert.True(t, h.exists(unitsDir+"/"+EnrollUnit))

	calls := h.sys.callList()
	assert.Contains(t, calls, "systemctl disable --now "+ConfigurePathUnit)
	assert.Equal(t, "systemctl restart "+EnrollUnit, calls[len(calls)-1], "the service restarts in its normal mode last")
}

// Configure checks the pin against root's copy of the deployment's CA,
// so a service that swaps its own copy can't slip in another root.
func TestConfigureFromAwait_TrustsOnlyRootsCopyOfTheCA(t *testing.T) {
	t.Parallel()

	h, _, _ := awaitRig(t)
	swapped, swappedPin := testCA(t, "swapped")
	h.write(AwaitDir+"/"+caFile, string(swapped), 0o600)
	handAddress(h, addressWithPin(t, swappedPin))

	_, err := h.host.ConfigureFromAwait(context.Background())
	require.ErrorIs(t, err, ErrCAPinMismatch)
	assert.False(t, h.exists(EnrollmentPath))
	assert.True(t, h.exists(AwaitDir+"/"+awaitAddrFile), "the refused address is left in place")
	assert.Contains(t, h.log.String(), AwaitDir+"/"+awaitAddrFile)
}

func TestConfigureFromAwait_RefusesAnAddressThatDoesNotDecode(t *testing.T) {
	t.Parallel()

	h, _, _ := awaitRig(t)
	handAddress(h, "https://console.example.com/#/enroll/not-a-payload")

	_, err := h.host.ConfigureFromAwait(context.Background())
	require.Error(t, err)
	assert.False(t, h.exists(EnrollmentPath))
	assert.True(t, h.exists(AwaitDir+"/"+awaitAddrFile))
}

func TestConfigureFromAwait_RefusesPlantedFiles(t *testing.T) {
	t.Parallel()

	names := []string{awaitAddrFile, readyFile}

	for i, kind := range plantKinds {
		name := names[i%len(names)]

		t.Run(name+"/"+kind, func(t *testing.T) {
			t.Parallel()

			h, _, pin := awaitRig(t)
			handAddress(h, addressWithPin(t, pin))

			abs := AwaitDir + "/" + name
			left := h.plant(kind, abs)

			_, err := h.host.ConfigureFromAwait(context.Background())
			h.requireRefused(err, abs)
			left()
			assert.False(t, h.exists(EnrollmentPath))
		})
	}
}

func TestConfigure_WritesTheAddressAndStarts(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	require.NoError(t, os.Remove(h.path(EnrollmentPath)))

	_, pin := testCA(t, "deployment")
	address := addressWithPin(t, pin)

	out, err := h.host.Configure(context.Background(), "  "+address+"\n")
	require.NoError(t, err)
	assert.True(t, out.Changed)
	assert.Equal(t, address+"\n", string(h.read(EnrollmentPath)))
	assert.Contains(t, h.sys.callList(), "systemctl restart "+EnrollUnit)

	again, err := h.host.Configure(context.Background(), address)
	require.NoError(t, err)
	assert.False(t, again.Changed)
	assert.Equal(t, out.Prepared.RequestID, again.Prepared.RequestID)

	_, err = h.host.Configure(context.Background(), "http://console.example.com/")
	require.Error(t, err)
	assert.Equal(t, address+"\n", string(h.read(EnrollmentPath)))
}

func TestSetup_InstallsTheUnits(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	_, err := h.host.Setup(context.Background(), false)
	require.NoError(t, err)

	for _, u := range enrollUnits {
		assert.Equal(t, os.FileMode(0o644), h.mode(unitsDir+"/"+u.name).Perm(), u.name)
	}

	calls := h.sys.callList()
	assert.Contains(t, calls, "systemctl daemon-reload")
	assert.Contains(t, calls, "systemctl enable --now "+InstallPathUnit)
	assert.NotContains(t, calls, "systemctl restart "+EnrollUnit)

	_, err = h.host.Setup(context.Background(), true)
	require.NoError(t, err)
	assert.Contains(t, h.sys.callList(), "systemctl restart "+EnrollUnit)

	require.NoError(t, os.Remove(h.path(EnrollmentPath)))

	_, err = h.host.Setup(context.Background(), true)
	require.ErrorIs(t, err, ErrNotConfigured)
}

func TestUnits_HardenTheService(t *testing.T) {
	t.Parallel()

	text, ok := UnitText(EnrollUnit)
	require.True(t, ok)

	for _, line := range []string{
		"User=bloc-enroll", "NoNewPrivileges=yes", "ProtectSystem=strict", "ProtectHome=yes",
		"CapabilityBoundingSet=\n", "RestartPreventExitStatus=2 3",
		"InaccessiblePaths=-/etc/ssh -/etc/bloc-worker/pending -/etc/bloc-worker/await",
		"ExecStart=/usr/local/bin/ocfp --no-log worker enroll run",
	} {
		assert.Contains(t, text, line)
	}

	for _, u := range []string{InstallPathUnit, ConfigurePathUnit} {
		text, ok := UnitText(u)
		require.True(t, ok)
		assert.Contains(t, text, "PathModified=/var/lib/bloc-enroll/")
	}

	_, ok = UnitText("ssh.service")
	assert.False(t, ok)
}

// With no address, Setup still installs the units, so a later address
// only has to start the service, and it leaves the service stopped.
func TestSetup_InstallsTheUnitsButStaysStoppedWithNoAddress(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	require.NoError(t, os.Remove(h.path(EnrollmentPath)))

	_, err := h.host.Setup(context.Background(), true)
	require.ErrorIs(t, err, ErrNotConfigured)

	for _, u := range enrollUnits {
		assert.True(t, h.exists(unitsDir+"/"+u.name), u.name)
	}

	calls := h.sys.callList()
	assert.Contains(t, calls, "systemctl enable --now "+InstallPathUnit)
	assert.NotContains(t, calls, "systemctl restart "+EnrollUnit)
	assert.False(t, h.exists(PendingDir), "nothing is prepared")
}

// A rerun of the bootstrap on a bastion whose worker is installed must
// not mint new keys and send a second request.
func TestSetup_LeavesAnInstalledWorkerAlone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	r := newRelease(t, releaseSpec{})
	h.installReady(r)

	_, err := h.host.Install(context.Background(), r.roots, testArch)
	require.NoError(t, err)
	require.True(t, h.exists(EnrollmentPath), "the address stays after the install")

	calls := len(h.sys.callList())

	_, err = h.host.Setup(context.Background(), true)
	require.ErrorIs(t, err, ErrWorkerInstalled)

	_, pin := testCA(t, "deployment")
	_, err = h.host.Configure(context.Background(), addressWithPin(t, pin))
	require.ErrorIs(t, err, ErrWorkerInstalled)

	assert.False(t, h.exists(PendingDir))
	assert.False(t, h.exists(StateDir))
	assert.False(t, h.exists(unitsDir+"/"+EnrollUnit))
	assert.Len(t, h.sys.callList(), calls, "no unit is touched")
}
