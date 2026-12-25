//go:build unix

package jobexec

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// The fake token the tests send, and the path the verb writes it to when
// the bloc config names none.
const (
	testCFToken     = "fake-cf-token-Zx81Qm4Kd7Tn2Vb6"
	testCFTokenPath = "secret/" + testBlocBloc + "/cloudflare"
	testCFTokenRef  = testCFTokenPath + ":api_token"
)

// tokenTestVault is a bloc vault that keeps what the verb writes.
type tokenTestVault struct {
	data map[string]map[string]any

	// setErr and getErr fail every write and read, and mangle stores a
	// value other than the one written.
	setErr, getErr error
	mangle         bool

	sets int
}

func (v *tokenTestVault) Set(p, key string, value any) error {
	if v.setErr != nil {
		return v.setErr
	}

	v.sets++

	if v.data[p] == nil {
		v.data[p] = map[string]any{}
	}

	if v.mangle {
		value = "something-else"
	}

	v.data[p][key] = value

	return nil
}

func (v *tokenTestVault) GetAll(p string) (map[string]any, error) {
	if v.getErr != nil {
		return nil, v.getErr
	}

	d, ok := v.data[p]
	if !ok {
		return nil, vault.ErrNoSecretFoundAtPath(p)
	}

	return d, nil
}

// tokenFake is the verb with a bloc config in a file and a fake vault.
type tokenFake struct {
	s    ingressToken
	cfg  *config.Config
	v    *tokenTestVault
	file string

	// vaultErr fails opening the vault.
	vaultErr error
}

const tokenConfigFile = `# the bloc config
blocs:
  ocfp-lab-y:
    provider: pve
    cloudflare:
      zone: example.com
`

func tokenFakeWith(t *testing.T) *tokenFake {
	t.Helper()

	f := &tokenFake{
		v:    &tokenTestVault{data: map[string]map[string]any{testCFTokenPath: {"note": "kept"}}},
		file: filepath.Join(t.TempDir(), "config.yml"),
	}

	must(t, os.WriteFile(f.file, []byte(tokenConfigFile), 0o600))

	f.cfg = &config.Config{
		Name:       testBlocBloc,
		SourcePath: f.file,
		Cloudflare: &config.CloudflareConfig{Zone: "example.com"},
	}

	f.s = ingressToken{
		stateHome: filepath.Join(t.TempDir(), "state"),
		bloc:      func() (string, error) { return testBlocBloc, nil },
		config:    func(string) (*config.Config, error) { return f.cfg, nil },
		vault: func(string) (tokenVault, error) {
			if f.vaultErr != nil {
				return nil, f.vaultErr
			}

			return f.v, nil
		},
	}

	return f
}

// runTokenSet runs token.set with input as its input line, and fails when
// any record the job wrote holds the fake token.
func runTokenSet(t *testing.T, f *tokenFake, input string) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)
	if input != "" {
		j.input = []byte(input)
	}

	code, err := f.s.set(t.Context(), j)
	if err != nil {
		t.Fatalf("%s = %d, %v", verbIngressTokenSet, code, err)
	}

	if bytes.Contains(buf.Bytes(), []byte(testCFToken)) {
		t.Errorf("the job's records hold the token: %q", buf.String())
	}

	return code, mgmtRecordsOf(t, buf)
}

func TestIngressTokenSetIsRegisteredWithAnInputLine(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbIngressTokenSet]
	if !ok || v.run == nil || v.cancelBudget != ingressTokenBudget {
		t.Fatalf("verb %s is %+v, %v", verbIngressTokenSet, v, ok)
	}

	if v.input.max != ingressTokenMax || v.input.code != blocenv.CodeIngressTokenInvalid {
		t.Errorf("verb %s takes input %+v", verbIngressTokenSet, v.input)
	}
}

func TestIngressTokenSetWritesTheDefaultPathAndRecordsIt(t *testing.T) {
	t.Parallel()

	f := tokenFakeWith(t)

	code, got := runTokenSet(t, f, testCFToken)
	if code != 0 {
		t.Fatalf("exit code %d: %v", code, got.steps())
	}

	if want := stepsOf(blocStepRender, ingressStepWrite); !slices.Equal(got.steps(), want) {
		t.Errorf("steps = %q, want %q", got.steps(), want)
	}

	if v := f.v.data[testCFTokenPath]; v["api_token"] != testCFToken || v["note"] != "kept" {
		t.Error("the vault does not hold the token beside the path's other keys")
	}

	if f.cfg.Cloudflare.APITokenVaultPath != testCFTokenRef {
		t.Errorf("the config's path is %q, want %q", f.cfg.Cloudflare.APITokenVaultPath, testCFTokenRef)
	}

	data, err := os.ReadFile(f.file)
	must(t, err)

	if !strings.Contains(string(data), `api_token_vault_path: "`+testCFTokenRef+`"`) || !strings.Contains(string(data), "# the bloc config") {
		t.Errorf("the bloc config file does not record the path:\n%s", data)
	}

	if bytes.Contains(data, []byte(testCFToken)) {
		t.Error("the bloc config file holds the token")
	}

	if msg := got.finished(ingressStepWrite).Message; !strings.Contains(msg, testCFTokenRef) {
		t.Errorf("the write step says %q, want the path:key it wrote", msg)
	}
}

func TestIngressTokenSetWritesThePathTheConfigNames(t *testing.T) {
	t.Parallel()

	f := tokenFakeWith(t)
	f.cfg.Cloudflare.APITokenVaultPath = "secret/shared/cf:token"

	code, got := runTokenSet(t, f, testCFToken)
	if code != 0 {
		t.Fatalf("exit code %d: %v", code, got.steps())
	}

	if f.v.data["secret/shared/cf"]["token"] != testCFToken {
		t.Error("the vault does not hold the token at the path the config names")
	}

	if _, ok := f.v.data[testCFTokenPath]["api_token"]; ok {
		t.Error("the verb wrote the default path too")
	}

	data, err := os.ReadFile(f.file)
	must(t, err)

	if string(data) != tokenConfigFile {
		t.Errorf("the bloc config file changed though it names its own path:\n%s", data)
	}
}

func TestIngressTokenSetRefuses(t *testing.T) {
	t.Parallel()

	leak := errors.New("vault said no to " + testCFToken)

	for _, tc := range []struct {
		name, input, step, code string
		edit                    func(*tokenFake)
	}{
		{"no input line", "", blocStepRender, blocenv.CodeIngressTokenInvalid, nil},
		{"a token with a space", "fake token", blocStepRender, blocenv.CodeIngressTokenInvalid, nil},
		{"a token with a tab", "fake\ttoken", blocStepRender, blocenv.CodeIngressTokenInvalid, nil},
		{"a token with a line break", "fake\rtoken", blocStepRender, blocenv.CodeIngressTokenInvalid, nil},
		{"a token that is not ASCII", "fake-tökén", blocStepRender, blocenv.CodeIngressTokenInvalid, nil},
		{"a token one byte too long", strings.Repeat("t", ingressTokenMax+1), blocStepRender, blocenv.CodeIngressTokenInvalid, nil},
		{"a bloc config with a literal token", testCFToken, blocStepRender, blocenv.CodeIngressTokenShadowed, func(f *tokenFake) {
			f.cfg.Cloudflare.APIToken = "fake-literal-token"
		}},
		{"a bloc the host cannot name", testCFToken, blocStepRender, blocenv.CodeIngressConfigMissing, func(f *tokenFake) {
			f.s.bloc = func() (string, error) { return "", errors.New("no enrollment") }
		}},
		{"a bloc config that does not load", testCFToken, blocStepRender, blocenv.CodeIngressConfigMissing, func(f *tokenFake) {
			f.s.config = func(string) (*config.Config, error) { return nil, errors.New("broken") }
		}},
		{"a path the config names that has no key", testCFToken, blocStepRender, blocenv.CodeIngressConfigMissing, func(f *tokenFake) {
			f.cfg.Cloudflare.APITokenVaultPath = "secret/shared/cf"
		}},
		{"a vault that cannot be reached", testCFToken, ingressStepWrite, blocenv.CodeIngressTokenWriteFailed, func(f *tokenFake) {
			f.vaultErr = leak
		}},
		{"a vault that refuses the write", testCFToken, ingressStepWrite, blocenv.CodeIngressTokenWriteFailed, func(f *tokenFake) {
			f.v.setErr = leak
		}},
		{"a vault that cannot read the token back", testCFToken, ingressStepWrite, blocenv.CodeIngressTokenWriteFailed, func(f *tokenFake) {
			f.v.getErr = leak
		}},
		{"a vault that holds another value", testCFToken, ingressStepWrite, blocenv.CodeIngressTokenWriteFailed, func(f *tokenFake) {
			f.v.mangle = true
		}},
		{"a bloc config that cannot record the path", testCFToken, ingressStepWrite, blocenv.CodeIngressTokenWriteFailed, func(f *tokenFake) {
			f.cfg.SourcePath = ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := tokenFakeWith(t)
			if tc.edit != nil {
				tc.edit(f)
			}

			code, got := runTokenSet(t, f, tc.input)
			wantRefused(t, code, got, tc.step, tc.code)

			if tc.step == blocStepRender && f.v.sets != 0 {
				t.Error("a refusal before the write wrote the vault")
			}

			msg := got.finished(tc.step).Message
			if strings.Contains(msg, "fake-literal-token") || (tc.input != "" && strings.Contains(msg, tc.input)) {
				t.Errorf("the refusal %q quotes a token", msg)
			}
		})
	}
}

// runTokenStatus runs token.status, and fails when any record the job
// wrote holds the fake token or the vault was written.
func runTokenStatus(t *testing.T, f *tokenFake) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.s.status(t.Context(), j)
	if err != nil {
		t.Fatalf("%s = %d, %v", verbIngressTokenStatus, code, err)
	}

	if bytes.Contains(buf.Bytes(), []byte(testCFToken)) || bytes.Contains(buf.Bytes(), []byte("fake-literal-token")) {
		t.Errorf("the job's records hold a token: %q", buf.String())
	}

	if f.v.sets != 0 {
		t.Error("the status verb wrote the vault")
	}

	return code, mgmtRecordsOf(t, buf)
}

// stdoutLines is every log line the job wrote on stdout.
func (r mgmtRecords) stdoutLines() []string {
	var out []string

	for _, l := range r.logs {
		if s, ok := strings.CutPrefix(l, "stdout: "); ok {
			out = append(out, s)
		}
	}

	return out
}

func TestIngressTokenStatusIsRegisteredWithNoInput(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbIngressTokenStatus]
	if !ok || v.run == nil || v.cancelBudget != ingressTokenBudget || v.input.takes() {
		t.Fatalf("verb %s is %+v, %v", verbIngressTokenStatus, v, ok)
	}
}

func TestIngressTokenStatusReportsWhetherTheTokenIsSet(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		edit func(*tokenFake)
		want string
	}{
		{"a token at the default path", func(f *tokenFake) { f.v.data[testCFTokenPath]["api_token"] = testCFToken }, `{"set":true}`},
		{"a token at the path the config names", func(f *tokenFake) {
			f.cfg.Cloudflare.APITokenVaultPath = "secret/shared/cf:token"
			f.v.data["secret/shared/cf"] = map[string]any{"token": testCFToken}
		}, `{"set":true}`},
		{"a literal token in the bloc config", func(f *tokenFake) {
			f.cfg.Cloudflare.APIToken = "fake-literal-token"
			f.vaultErr = errors.New("the vault is not opened for a literal token")
		}, `{"set":true}`},
		{"a path the vault lacks", func(f *tokenFake) { delete(f.v.data, testCFTokenPath) }, `{"set":false}`},
		{"a path without the key", func(*tokenFake) {}, `{"set":false}`},
		{"an empty token", func(f *tokenFake) { f.v.data[testCFTokenPath]["api_token"] = "  " }, `{"set":false}`},
		{"a token that is not a string", func(f *tokenFake) { f.v.data[testCFTokenPath]["api_token"] = 42 }, `{"set":false}`},
		{"a bloc config with no cloudflare block", func(f *tokenFake) {
			f.cfg.Cloudflare = nil
			f.v.data[testCFTokenPath]["api_token"] = testCFToken
		}, `{"set":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := tokenFakeWith(t)
			tc.edit(f)

			code, got := runTokenStatus(t, f)
			if code != 0 {
				t.Fatalf("exit code %d: %v", code, got.steps())
			}

			if want := stepsOf(blocStepRender, ingressStepCheck); !slices.Equal(got.steps(), want) {
				t.Errorf("steps = %q, want %q", got.steps(), want)
			}

			if lines := got.stdoutLines(); !slices.Equal(lines, []string{tc.want}) {
				t.Errorf("stdout = %q, want the one line %s", lines, tc.want)
			}

			data, err := os.ReadFile(f.file)
			must(t, err)

			if string(data) != tokenConfigFile {
				t.Errorf("the status verb changed the bloc config file:\n%s", data)
			}
		})
	}
}

func TestIngressTokenStatusRefuses(t *testing.T) {
	t.Parallel()

	leak := errors.New("vault said no")

	for _, tc := range []struct {
		name, step, code string
		edit             func(*tokenFake)
	}{
		{"a bloc the host cannot name", blocStepRender, blocenv.CodeIngressConfigMissing, func(f *tokenFake) {
			f.s.bloc = func() (string, error) { return "", errors.New("no enrollment") }
		}},
		{"a path the config names that has no key", blocStepRender, blocenv.CodeIngressConfigMissing, func(f *tokenFake) {
			f.cfg.Cloudflare.APITokenVaultPath = "secret/shared/cf"
		}},
		{"a vault that cannot be reached", ingressStepCheck, blocenv.CodeIngressTokenReadFailed, func(f *tokenFake) {
			f.vaultErr = leak
		}},
		{"a vault that cannot be read", ingressStepCheck, blocenv.CodeIngressTokenReadFailed, func(f *tokenFake) {
			f.v.getErr = leak
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := tokenFakeWith(t)
			f.v.data[testCFTokenPath]["api_token"] = testCFToken
			tc.edit(f)

			code, got := runTokenStatus(t, f)
			wantRefused(t, code, got, tc.step, tc.code)

			if lines := got.stdoutLines(); len(lines) != 0 {
				t.Errorf("a refused status wrote %q on stdout", lines)
			}
		})
	}
}
