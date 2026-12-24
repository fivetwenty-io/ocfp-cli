package commands

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/vaultinspect"
)

// inspectSecret is the value of every key of the fixture vault.
const inspectSecret = "fixture-inspect-secret-6d0f"

// inspectVault is a vault with one secret, whose reads fail with err when
// it is set. It counts them.
type inspectVault struct {
	err   error
	reads int
}

func (v *inspectVault) GetAll(p string) (map[string]any, error) {
	v.reads++

	if v.err != nil {
		return nil, v.err
	}

	if p != "secret/config/lab" {
		return nil, vault.ErrNoSecretFoundAtPath(p)
	}

	return map[string]any{"token": inspectSecret}, nil
}

func (v *inspectVault) List(string) ([]string, error) {
	v.reads++

	return nil, v.err
}

func (v *inspectVault) Version(string) (vault.SecretVersion, error) {
	return vault.SecretVersion{}, v.err
}

// runVaultInspect runs one of the two commands over v, or over a host with
// no access to a vault when v is nil.
func runVaultInspect(t *testing.T, name string, v *inspectVault, flagBloc, stdin string, args ...string) (string, string, error) {
	t.Helper()

	deps := vaultInspectDeps{
		open: func(string) (vaultinspect.Reader, error) {
			if v == nil {
				return nil, errors.New("no target, token " + inspectSecret)
			}

			return v, nil
		},
		flagBloc: func() string { return flagBloc },
		resolve:  func() string { return "lab" },
		now:      func() time.Time { return time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC) },
	}

	cmd := newVaultTreeCmd(deps)
	if name == "certificates" {
		cmd = newVaultCertificatesCmd(deps)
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
