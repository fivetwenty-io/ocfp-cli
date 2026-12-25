package commands

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultinspect"
)

// inspectSecret is the value of every key of the fixture vault.
const inspectSecret = "fixture-inspect-secret-6d0f"

// inspectTime is how long a test's command reads a vault for.
const inspectTime = time.Second

// inspectVault is a vault with one secret, whose reads fail with err when
// it is set, and whose lists wait for hang when it is set. It counts them.
type inspectVault struct {
	err   error
	reads int
	hang  chan struct{}

	// handoff is the record of the encrypted unseal shares.
	handoff map[string]any
}

// inspectHandoff is where the fixture vault's bloc keeps that record.
const inspectHandoff = "secret/lab/mgmt/openbao/vault/seal/handoff"

func (v *inspectVault) GetAll(p string) (map[string]any, error) {
	v.reads++

	if v.hang != nil {
		<-v.hang
	}

	if v.err != nil {
		return nil, v.err
	}

	if p == inspectHandoff && v.handoff != nil {
		return v.handoff, nil
	}

	if p != "secret/config/lab" {
		return nil, vault.ErrNoSecretFoundAtPath(p)
	}

	return map[string]any{"token": inspectSecret}, nil
}

func (v *inspectVault) List(string) ([]string, error) {
	v.reads++

	if v.hang != nil {
		<-v.hang
	}

	return nil, v.err
}

func (v *inspectVault) Version(string) (vault.SecretVersion, error) {
	return vault.SecretVersion{}, v.err
}

// sealFixture is a sealed management vault.
//
//nolint:gochecknoglobals // a constant of the tests, which Go has no struct constants for
var sealFixture = vault.SealStatus{Initialized: true, Sealed: true, Shamir: true, Shares: 5, Threshold: 3, Progress: 1}

// runVaultInspect runs one of the four commands over v, or over a host
// with no access to a vault when v is nil.
func runVaultInspect(t *testing.T, name string, v *inspectVault, flagBloc, stdin string, args ...string) (string, string, error) {
	t.Helper()

	deps := vaultInspectDeps{
		open: func(string) (vaultinspect.Reader, error) {
			if v == nil {
				return nil, errors.New("no target, token " + inspectSecret)
			}

			return v, nil
		},
		seal: func(ctx context.Context, _ string) (vault.SealStatus, error) {
			switch {
			case v == nil:
				return vault.SealStatus{}, vault.ErrNoBlocForVaultTarget
			case v.hang != nil:
				<-ctx.Done()

				return vault.SealStatus{}, ctx.Err()
			}

			v.reads++

			return sealFixture, v.err
		},
		kit:      func(string) (string, error) { return "openbao", nil },
		flagBloc: func() string { return flagBloc },
		resolve:  func() string { return "lab" },
		now:      func() time.Time { return time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC) },

		certificatesTime: inspectTime,
		treeTime:         inspectTime,
		sealTime:         inspectTime,
	}

	cmd := newVaultTreeCmd(deps)

	switch name {
	case "certificates":
		cmd = newVaultCertificatesCmd(deps)
	case "seal-status":
		cmd = newVaultSealStatusCmd(deps)
	case "sealed-shares":
		cmd = newVaultSealedSharesCmd(deps)
	}

	var stdout, stderr bytes.Buffer

	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)

	err := cmd.ExecuteContext(context.Background())

	return stdout.String(), stderr.String(), err
}

func TestVaultInspectWritesOneLineOfJSON(t *testing.T) {
	t.Parallel()

	out, stderr, err := runVaultInspect(t, "certificates", &inspectVault{}, "", "")
	if want := `{"readAt":"2026-12-24T00:00:00Z","certificates":[],"unread":[],"truncated":false}` + "\n"; err != nil || out != want || stderr != "" {
		t.Errorf("certificates: %q, stderr %q, %v; want %q", out, stderr, err, want)
	}

	out, stderr, err = runVaultInspect(t, "tree", &inspectVault{}, "", `{"path":"secret/config/lab"}`)
	if want := `{"path":"secret/config/lab","folders":[],"secrets":[],"keys":["token"],"version":0,"updatedAt":"","truncated":false}` + "\n"; err != nil || out != want || stderr != "" {
		t.Errorf("tree: %q, stderr %q, %v; want %q", out, stderr, err, want)
	}

	out, stderr, err = runVaultInspect(t, "seal-status", &inspectVault{}, "", "")
	if want := `{"readAt":"2026-12-24T00:00:00Z","bloc":"lab","vault":"management","env":"lab-mgmt","kit":"openbao","sealType":"shamir","initialized":true,"sealed":true,"shares":5,"threshold":3,"progress":1}` + "\n"; err != nil || out != want || stderr != "" {
		t.Errorf("seal-status: %q, stderr %q, %v; want %q", out, stderr, err, want)
	}
}

// The encrypted shares come out as one line of JSON. A record that holds a
// share in plain text gives a code and nothing of the record.
func TestVaultSealedSharesWritesOnlyEncryptedShares(t *testing.T) {
	t.Parallel()

	const fingerprint = "0123456789ABCDEF0123456789ABCDEF01234567"

	share := sealedShareFixture(t)
	record := map[string]any{
		"shares": "1", "threshold": "1", "handed_off_at": "2026-12-20T00:00:00Z",
		"holder1": "Holder <holder@example.test>", "fingerprint1": fingerprint, "share1": share,
	}

	out, stderr, err := runVaultInspect(t, "sealed-shares", &inspectVault{handoff: record}, "", "")
	if want := `{"readAt":"2026-12-24T00:00:00Z","bloc":"lab","env":"lab-mgmt","kit":"openbao","threshold":1,"handedOffAt":"2026-12-20T00:00:00Z","shares":[{"number":1,"holder":"Holder \u003cholder@example.test\u003e","fingerprint":"` +
		fingerprint + `","share":"` + share + `"}]}` + "\n"; err != nil || out != want || stderr != "" {
		t.Errorf("sealed-shares: %q, stderr %q, %v; want %q", out, stderr, err, want)
	}

	record["share1"] = inspectSecret

	out, stderr, err = runVaultInspect(t, "sealed-shares", &inspectVault{handoff: record}, "", "")

	var exit *ExitError
	if want := `vault sealed-shares: VAULT_SHARES_INVALID at "` + inspectHandoff + `"` + "\n"; !errors.As(err, &exit) || exit.Code != 2 || out != "" || stderr != want {
		t.Errorf("a plain share: stdout %q, stderr %q, %v; want exit 2 with %q", out, stderr, err, want)
	}

	out, stderr, err = runVaultInspect(t, "sealed-shares", &inspectVault{}, "", "")
	if want := `vault sealed-shares: VAULT_SHARES_NONE at "` + inspectHandoff + `"` + "\n"; !errors.As(err, &exit) || exit.Code != 2 || out != "" || stderr != want {
		t.Errorf("no handoff: stdout %q, stderr %q, %v; want exit 2 with %q", out, stderr, err, want)
	}
}

// sealedShareFixture is a share sealed to a holder made for the test.
func sealedShareFixture(t *testing.T) string {
	t.Helper()

	e, err := openpgp.NewEntity("Holder", "", "holder@example.test", nil)
	require.NoError(t, err)

	var key bytes.Buffer

	w, err := armor.Encode(&key, openpgp.PublicKeyType, nil)
	require.NoError(t, err)
	require.NoError(t, e.Serialize(w))
	require.NoError(t, w.Close())

	h, err := vault.ReadHolder(key.Bytes())
	require.NoError(t, err)

	share, err := h.Seal([]byte(inspectSecret))
	require.NoError(t, err)

	return share
}

// The seal's own command fails with a code too, and takes no request.
func TestVaultSealStatusFailuresAreCoded(t *testing.T) {
	t.Parallel()

	for code, v := range map[vaultinspect.Code]*inspectVault{
		vaultinspect.CodeAccessMissing: nil,
		vaultinspect.CodeReadFailed:    {err: errors.New("bad body " + inspectSecret)},
	} {
		out, stderr, err := runVaultInspect(t, "seal-status", v, "", "")

		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 2 || out != "" || stderr != "vault seal-status: "+string(code)+"\n" {
			t.Errorf("stdout %q, stderr %q, %v; want exit 2 with %s alone", out, stderr, err, code)
		}
	}
}

// Each coded failure exits 2 with its code on stderr and nothing on
// stdout, and never with the text of the failure under it.
func TestVaultInspectFailuresAreCoded(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		v     *inspectVault
		stdin string
		code  vaultinspect.Code
	}{
		{"no access", nil, `{"path":""}`, vaultinspect.CodeAccessMissing},
		{"a failed read", &inspectVault{err: errors.New("bad body " + inspectSecret)}, `{"path":""}`, vaultinspect.CodeReadFailed},
		{"a path outside the bloc", &inspectVault{}, `{"path":"secret/config/other"}`, vaultinspect.CodePathOutside},
	}

	for _, tc := range cases {
		out, stderr, err := runVaultInspect(t, "tree", tc.v, "", tc.stdin)

		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 2 {
			t.Errorf("%s: err = %v, want exit 2", tc.name, err)
		}

		if out != "" || !strings.HasPrefix(stderr, "vault tree: "+string(tc.code)) {
			t.Errorf("%s: stdout %q, stderr %q; want the code %s", tc.name, out, stderr, tc.code)
		}

		if strings.Contains(stderr+err.Error(), inspectSecret) {
			t.Errorf("%s: the failure quotes the text under it", tc.name)
		}
	}
}

func TestVaultInspectRefusesBeforeItReads(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		flagBloc string
		stdin    string
		args     []string
	}{
		{"no request", "", "", nil},
		{"no path", "", "{}", nil},
		{"another member", "", `{"path":"","value":"` + inspectSecret + `"}`, nil},
		{"two requests", "", `{"path":""}{"path":""}`, nil},
		{"a request that is too long", "", `{"path":"` + strings.Repeat("a", maxTreeRequest) + `"}`, nil},
		{"another output", "", `{"path":""}`, []string{"--output", "text"}},
		{"two blocs", "other", `{"path":""}`, []string{"lab"}},
		{"not a bloc", "", `{"path":""}`, []string{"../lab"}},
	}

	for _, tc := range cases {
		v := &inspectVault{}

		out, stderr, err := runVaultInspect(t, "tree", v, tc.flagBloc, tc.stdin, tc.args...)
		if err == nil || out != "" || v.reads != 0 {
			t.Errorf("%s: err = %v, stdout %q, %d reads; want a refusal before any read", tc.name, err, out, v.reads)

			continue
		}

		if strings.Contains(stderr+err.Error(), inspectSecret) {
			t.Errorf("%s: the refusal quotes the request", tc.name)
		}
	}
}

// Each command gives up on a vault that never answers, and the host's own
// limits are set.
func TestVaultInspectGivesUpOnASilentVault(t *testing.T) {
	t.Parallel()

	host := hostInspectDeps()
	if host.certificatesTime != 90*time.Second || host.treeTime != 5*time.Second || host.sealTime != 5*time.Second {
		t.Errorf("the host's limits are %s, %s, and %s", host.certificatesTime, host.treeTime, host.sealTime)
	}

	for _, name := range []string{"certificates", "tree", "seal-status", "sealed-shares"} {
		v := &inspectVault{hang: make(chan struct{})}
		t.Cleanup(func() { close(v.hang) })

		out, stderr, err := runVaultInspect(t, name, v, "", `{"path":""}`)

		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != 2 || out != "" || !strings.Contains(stderr, string(vaultinspect.CodeUnreachable)) {
			t.Errorf("%s: stdout %q, stderr %q, %v; want exit 2 with %s", name, out, stderr, err, vaultinspect.CodeUnreachable)
		}
	}
}

// The kit's unseal addon can't open a vault that Genesis keeps its own secrets
// in, so the help names the command that can and says where the addon works.
func TestVaultSealStatusHelpNamesWhatOpensAMigratedVault(t *testing.T) {
	t.Parallel()

	help := strings.Join(strings.Fields(newVaultSealStatusCmd(hostInspectDeps()).Long), " ")

	for _, want := range []string{
		"Once the bloc's secrets have moved into that vault, 'ocfp vault unseal' opens it.",
		"The kit's unseal addon opens it only while Genesis keeps its own secrets in another vault.",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("the help lacks %q:\n%s", want, help)
		}
	}
}
