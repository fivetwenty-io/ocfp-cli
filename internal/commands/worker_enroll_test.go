package commands

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// The root steps refuse to run without root, before they read anything.
func TestWorkerEnroll_RootStepsNeedRoot(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("the test runs as root, so the refusal can't be seen")
	}

	for _, args := range [][]string{
		{"enroll", "prepare"},
		{"enroll", "prepare", "--start"},
		{"enroll", "prepare", "--start", "--anew"},
		{"enroll", "install"},
		{"enroll", "configure", "https://console.example.com/"},
		{"enroll", "configure", "--from-await"},
		{"enroll", "await", "--url", "https://console.example.com/x", "--ca-file", "/nonexistent"},
	} {
		cmd := NewWorkerCmd()
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})

		require.ErrorIs(t, cmd.Execute(), errNotRoot, args)
	}
}

// Prepare, configure, and await refuse a wrong use before they check for root.
func TestWorkerEnroll_RefusesAWrongUse(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"enroll", "prepare", "--anew"},
		{"enroll", "configure"},
		{"enroll", "configure", "--from-await", "https://console.example.com/"},
		{"enroll", "await"},
		{"enroll", "await", "--url", "https://console.example.com/x"},
	} {
		cmd := NewWorkerCmd()
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})

		err := cmd.Execute()
		require.Error(t, err, args)
		require.NotErrorIs(t, err, errNotRoot, args)
	}
}

func TestWorkerEnroll_ReadToken(t *testing.T) {
	t.Parallel()

	token, err := readToken(strings.NewReader("  tok-123\nignored\n"))
	require.NoError(t, err)
	require.Equal(t, "tok-123", token)

	_, err = readToken(strings.NewReader("\n"))
	require.Error(t, err)
}

// A bastion with no enrollment address gets the same pointer that init
// prints, and the request for a new one fails instead of reporting success.
func TestWorkerEnroll_AnewWithNoAddressSaysWhereItComesFrom(t *testing.T) {
	t.Parallel()

	for _, bloc := range []string{"ocfp-lab-one", ""} {
		host := workerunit.Host{
			Layout:  workerunit.Layout{Root: t.TempDir()},
			Rules:   workerunit.Rules{Owner: workerunit.StatOwner},
			RootUID: os.Getuid(), RootGID: os.Getgid(),
		}

		want := "--bloc <bloc> --worker"

		if bloc != "" {
			p := host.Layout.P(workerunit.BlocPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte(bloc+"\n"), 0o644))

			want = "--bloc " + bloc + " --worker"
		}

		var out, errOut bytes.Buffer

		err := prepareAnew(context.Background(), host, &out, &errOut, false)
		require.ErrorIs(t, err, workerunit.ErrNotConfigured)
		assert.Contains(t, err.Error(), "the bloc's Workers tab")
		assert.Contains(t, err.Error(), want)
		assert.Empty(t, out.String()+errOut.String())
	}
}

// signingSystem signs with a host key of its own and runs nothing.
type signingSystem struct {
	workerunit.System

	key ed25519.PrivateKey
}

func (signingSystem) LookupUser(string) (int, int, bool, error) {
	return os.Getuid(), os.Getgid(), true, nil
}

func (signingSystem) Systemctl(context.Context, ...string) error { return nil }

func (s signingSystem) SignWithHostKey(_ context.Context, _, namespace string, msg []byte) ([]byte, error) {
	return sigchain.Sign(s.key, namespace, msg)
}

// The command says what becomes of the old request, then prints the new
// one, and prints no key of either.
func TestWorkerEnroll_AnewSaysWhatItDrops(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	sys := signingSystem{key: ed25519.NewKeyFromSeed(bytes.Repeat([]byte("k"), ed25519.SeedSize))}

	pub, err := ssh.NewPublicKey(sys.key.Public())
	require.NoError(t, err)

	address, err := os.ReadFile(filepath.Join("..", "..", "enroll", "testdata", "address.txt"))
	require.NoError(t, err)

	var log, out, errOut bytes.Buffer

	host := workerunit.Host{
		Layout: workerunit.Layout{Root: t.TempDir()}, Sys: sys, Log: &log,
		Rules:   workerunit.Rules{Owner: workerunit.StatOwner, Log: &log},
		RootUID: os.Getuid(), RootGID: os.Getgid(),
	}

	for abs, body := range map[string][]byte{
		workerunit.HostPublicKeyPath: ssh.MarshalAuthorizedKey(pub),
		workerunit.BlocPath:          []byte("ocfp-acme-prod\n"),
		workerunit.EnrollmentPath:    address,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(host.Layout.P(abs)), 0o755))
		require.NoError(t, os.WriteFile(host.Layout.P(abs), body, 0o644))
	}

	old, err := host.Setup(ctx, true)
	require.NoError(t, err)

	seeds := func() []string {
		names, err := filepath.Glob(host.Layout.P(workerunit.PendingDir) + "/*.nk")
		require.NoError(t, err)
		require.Len(t, names, 2)

		var all []string

		for _, name := range names {
			b, err := os.ReadFile(name)
			require.NoError(t, err)

			all = append(all, strings.TrimSpace(string(b)))
		}

		return all
	}

	keys := seeds()

	require.NoError(t, prepareAnew(ctx, host, &out, &errOut, false))
	assert.Equal(t, workerunit.DroppedSentence(old.RequestID)+"\n", errOut.String())
	assert.Contains(t, out.String(), "Approve it at:")

	for _, seed := range append(keys, seeds()...) {
		assert.NotContains(t, out.String()+errOut.String()+log.String(), seed)
	}
}
