package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshaccess"
)

// updateGolden rewrites the bosh access golden file from the command's
// output: go test ./internal/commands -run BoshAccessGolden -update-bosh-access
var updateGolden = flag.Bool("update-bosh-access", false, "rewrite the bosh access golden file")

// The client secrets of the fixture directors. Each test that checks what
// is logged looks for them.
const (
	accessMgmtSecret = "fixture-mgmt-secret-a41c"
	accessOCFSecret  = "fixture-ocf-secret-07de"
)

// accessCA is the test CA in testdata. It has no key anywhere.
func accessCA(t *testing.T) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("testdata", "bosh-access-ca.pem"))
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// accessExodus answers each environment's exodus from memory and records
// whom it asked.
type accessExodus struct {
	exodus map[string]map[string]any
	asked  []string
}

func (f *accessExodus) Exodus(_ context.Context, dir, env string) (map[string]any, error) {
	f.asked = append(f.asked, filepath.Base(dir)+"/"+env)

	e, ok := f.exodus[env]
	if !ok {
		return nil, errors.New("genesis failed")
	}

	return e, nil
}

// accessDirector is the exodus of a director at ip whose client secret is
// secret.
func accessDirector(ca, ip, secret string) map[string]any {
	return map[string]any{
		"url":                       "https://" + ip + ":25555",
		"ca_cert":                   ca,
		"uaa_url":                   "https://" + ip + ":8443",
		"uaa_ca_cert":               ca,
		"bloc_worker_client_id":     "fixture-client-9e3b",
		"bloc_worker_client_secret": secret,
		"admin_username":            "fixture-admin-user-c210",
		"admin_password":            "fixture-admin-password-5be2",
	}
}

// accessDeployments lays out a bosh repository shared by the blocs lab,
// lab-dbell, and other, and a vault repository beside it, and the exodus
// of every director in it.
func accessDeployments(t *testing.T) (string, *accessExodus) {
	t.Helper()

	root := t.TempDir()
	ca := accessCA(t)

	r := &accessExodus{exodus: map[string]map[string]any{}}

	writeAccessFile(t, root, "bosh/.genesis/config", "---\ndeployment_type: bosh\n")
	writeAccessFile(t, root, "vault/.genesis/config", "---\ndeployment_type: vault\n")
	writeAccessFile(t, root, "vault/lab-mgmt.yml", accessEnvFile("lab-mgmt"))

	for i, env := range []string{"lab-mgmt", "lab-ocf", "lab-ocf-edge", "lab-dbell-mgmt", "labx-mgmt", "other-mgmt"} {
		writeAccessFile(t, root, "bosh/"+env+".yml", accessEnvFile(env))
		r.exodus[env] = accessDirector(ca, fmt.Sprintf("10.0.%d.6", i), "fixture-"+env+"-secret")
	}

	r.exodus["lab-mgmt"]["bloc_worker_client_secret"] = accessMgmtSecret
	r.exodus["lab-ocf"]["bloc_worker_client_secret"] = accessOCFSecret

	return root, r
}

func writeAccessFile(t *testing.T, root, path, body string) {
	t.Helper()

	full := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func accessEnvFile(name string) string {
	return "---\nkit:\n  name: bosh\ngenesis:\n  env: " + name + "\n"
}

// accessOver reads the access record of a bloc from root through r, the
// way the host reads it through genesis.
func accessOver(root string, r *accessExodus) accessReadFunc {
	return func(ctx context.Context, bloc string, log *zap.SugaredLogger) (boshaccess.Access, error) {
		return readBlocAccess(ctx, bloc, root, r, nil, log)
	}
}

// accessRun is one run of bosh access.
type accessRun struct {
	stdout string
	stderr string
	err    error
	logs   *observer.ObservedLogs
}

// runBoshAccess runs bosh access with args over read, on a host whose
// --bloc is flagBloc and that resolves the bloc resolved, and logs to an
// observer.
func runBoshAccess(t *testing.T, read accessReadFunc, flagBloc, resolved string, args ...string) accessRun {
	t.Helper()

	core, logs := observer.New(zapcore.DebugLevel)

	cmd := newBoshAccessCmd(boshAccessDeps{
		read:     read,
		flagBloc: func() string { return flagBloc },
		resolve:  func() string { return resolved },
		log:      func() *zap.SugaredLogger { return zap.New(core).Sugar() },
	})

	var stdout, stderr bytes.Buffer

	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)

	err := cmd.ExecuteContext(context.Background())

	return accessRun{stdout: stdout.String(), stderr: stderr.String(), err: err, logs: logs}
}

// TestBoshAccessGolden pins the exact JSON line bosh access writes for the
// bloc lab: the schema the reader of the record parses.
func TestBoshAccessGolden(t *testing.T) {
	t.Parallel()

	root, r := accessDeployments(t)

	run := runBoshAccess(t, accessOver(root, r), "", "", "lab", "--output", "json")
	if run.err != nil {
		t.Fatalf("bosh access: %v\n%s", run.err, run.stderr)
	}

	golden := filepath.Join("testdata", "bosh-access.golden")

	if *updateGolden {
		if err := os.WriteFile(golden, []byte(run.stdout), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	want, err := os.ReadFile(golden) //nolint:gosec // the test's own golden file
	if err != nil {
		t.Fatal(err)
	}

	if run.stdout != string(want) {
		t.Fatalf("stdout is\n%s\nwant\n%s", run.stdout, want)
	}

	if run.stderr != "" {
		t.Errorf("stderr is %q, want nothing", run.stderr)
	}

	// The schema: one line, an object of directors, each with exactly the
	// seven members the reader parses.
	if strings.Count(run.stdout, "\n") != 1 || !strings.HasSuffix(run.stdout, "\n") {
		t.Error("the output is not one line")
	}

	var doc map[string][]map[string]json.RawMessage
	if err := json.Unmarshal([]byte(run.stdout), &doc); err != nil {
		t.Fatal(err)
	}

	if len(doc) != 1 || len(doc["directors"]) != 3 {
		t.Fatalf("the output is %v, want an object of three directors", doc)
	}

	members := []string{"caCert", "clientId", "clientSecret", "name", "uaaCaCert", "uaaUrl", "url"}

	for _, d := range doc["directors"] {
		var got []string
		for k := range d {
			got = append(got, k)
		}

		slices.Sort(got)

		if !slices.Equal(got, members) {
			t.Errorf("a director has the members %v, want %v", got, members)
		}
	}
}

// TestBoshAccessReadsOnlyTheBlocsDirectors checks that the bloc's mgmt and
// ocf directors and those named under them are read, and that no other
// bloc's director is asked, even one whose name starts with the bloc's.
func TestBoshAccessReadsOnlyTheBlocsDirectors(t *testing.T) {
	t.Parallel()

	root, r := accessDeployments(t)

	run := runBoshAccess(t, accessOver(root, r), "", "", "lab")
	if run.err != nil {
		t.Fatalf("bosh access: %v\n%s", run.err, run.stderr)
	}

	want := []string{"bosh/lab-mgmt", "bosh/lab-ocf", "bosh/lab-ocf-edge"}
	if !slices.Equal(r.asked, want) {
		t.Errorf("asked %v, want %v", r.asked, want)
	}

	var got boshaccess.Access
	if err := json.Unmarshal([]byte(run.stdout), &got); err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, d := range got.Directors {
		names = append(names, d.Name)
	}

	if !slices.Equal(names, []string{"lab-mgmt", "lab-ocf", "lab-ocf-edge"}) {
		t.Errorf("directors = %v, want the three of the bloc lab", names)
	}

	for _, other := range []string{"lab-dbell-mgmt", "labx-mgmt", "other-mgmt"} {
		if strings.Contains(run.stdout, other) {
			t.Errorf("the output holds the director %s of another bloc", other)
		}
	}
}

// TestBoshAccessResolvesTheBloc checks that the argument names the bloc,
// that --bloc and the host's own bloc name it without one, and that an
// argument that disagrees with --bloc is refused before anything is read.
func TestBoshAccessResolvesTheBloc(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		flagBloc string
		resolved string
		args     []string
		bloc     string
		fails    bool
	}{
		{"the argument", "", "other", []string{"lab"}, "lab", false},
		{"the argument and an equal flag", "lab", "lab", []string{"lab"}, "lab", false},
		{"the resolved bloc", "", "lab", nil, "lab", false},
		{"the argument against the flag", "other", "other", []string{"lab"}, "", true},
		{"no bloc", "", "", nil, "", true},
		{"a bloc that is not a name", "", "", []string{"../lab"}, "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var got []string

			read := func(_ context.Context, bloc string, _ *zap.SugaredLogger) (boshaccess.Access, error) {
				got = append(got, bloc)

				return boshaccess.Access{Directors: []boshaccess.Director{}}, nil
			}

			run := runBoshAccess(t, read, tc.flagBloc, tc.resolved, tc.args...)

			if tc.fails {
				if run.err == nil || len(got) != 0 || run.stdout != "" {
					t.Errorf("err = %v, read %v, stdout %q; want a refusal before any read", run.err, got, run.stdout)
				}

				return
			}

			if run.err != nil || !slices.Equal(got, []string{tc.bloc}) {
				t.Errorf("err = %v, read %v; want one read of %s", run.err, got, tc.bloc)
			}

			if run.stdout != "{\"directors\":[]}\n" {
				t.Errorf("stdout is %q, want an empty list", run.stdout)
			}
		})
	}
}

func TestBoshAccessWritesOnlyJSON(t *testing.T) {
	t.Parallel()

	root, r := accessDeployments(t)

	run := runBoshAccess(t, accessOver(root, r), "", "", "lab", "--output", "text")
	if !errors.Is(run.err, errBoshOutput) || run.stdout != "" || len(r.asked) != 0 {
		t.Errorf("err = %v, stdout %q, asked %v; want a refusal of text before any read", run.err, run.stdout, r.asked)
	}
}

// TestBoshAccessRefusesADirectorWithoutItsClient checks the coded exit: a
// director whose exodus lacks the client is refused with exit 2 and the
// code on stderr, and nothing reaches stdout.
func TestBoshAccessRefusesADirectorWithoutItsClient(t *testing.T) {
	t.Parallel()

	root, r := accessDeployments(t)
	delete(r.exodus["lab-ocf"], "bloc_worker_client_secret")

	run := runBoshAccess(t, accessOver(root, r), "", "", "lab")

	if ExitCode(run.err) != 2 {
		t.Fatalf("exit code %d, want 2: %v", ExitCode(run.err), run.err)
	}

	var reported *ExitError
	if !errors.As(run.err, &reported) {
		t.Fatal("the refusal is not reported by the command itself")
	}

	if run.stdout != "" {
		t.Errorf("stdout is %q, want nothing", run.stdout)
	}

	want := "bosh access: DIRECTOR_ACCESS_MISSING: the director lab-ocf has no usable bloc_worker_client_secret in its exodus\n"
	if run.stderr != want {
		t.Errorf("stderr is %q, want %q", run.stderr, want)
	}
}

// TestBoshAccessFailsWhenAnExodusCannotBeRead checks that an exodus that
// cannot be read fails with exit 1, names the director, and writes
// nothing to stdout.
func TestBoshAccessFailsWhenAnExodusCannotBeRead(t *testing.T) {
	t.Parallel()

	root, r := accessDeployments(t)
	delete(r.exodus, "lab-ocf-edge")

	run := runBoshAccess(t, accessOver(root, r), "", "", "lab")

	if ExitCode(run.err) != 1 || run.stdout != "" {
		t.Fatalf("exit code %d, stdout %q; want 1 and nothing", ExitCode(run.err), run.stdout)
	}

	if !errors.Is(run.err, boshaccess.ErrUnread) || !strings.Contains(run.err.Error(), "lab-ocf-edge") {
		t.Errorf("err = %v, want the unread director named", run.err)
	}
}

// TestBoshAccessLogsNoValue checks that neither the log nor stderr nor an
// error of bosh access holds a value of a director's exodus, on the path
// that answers and on the path that refuses, while stdout carries the
// record.
func TestBoshAccessLogsNoValue(t *testing.T) {
	t.Parallel()

	root, r := accessDeployments(t)
	values := accessValues(r)

	ok := runBoshAccess(t, accessOver(root, r), "", "", "lab")
	if ok.err != nil {
		t.Fatal(ok.err)
	}

	if !strings.Contains(ok.stdout, accessMgmtSecret) || !strings.Contains(ok.stdout, accessOCFSecret) {
		t.Fatal("stdout does not carry the record, so the check below would prove nothing")
	}

	if ok.logs.Len() == 0 {
		t.Fatal("bosh access logged nothing, so the check below would prove nothing")
	}

	delete(r.exodus["lab-ocf"], "uaa_url")

	refused := runBoshAccess(t, accessOver(root, r), "", "", "lab")
	if ExitCode(refused.err) != 2 {
		t.Fatalf("exit code %d, want 2", ExitCode(refused.err))
	}

	for _, run := range []accessRun{ok, refused} {
		texts := []string{run.stderr}
		if run.err != nil {
			texts = append(texts, run.err.Error())
		}

		for _, e := range run.logs.All() {
			texts = append(texts, e.Message, fmt.Sprint(e.ContextMap()))
		}

		for _, text := range texts {
			for _, v := range values {
				if strings.Contains(text, v) {
					t.Errorf("%q holds an exodus value", text)
				}
			}
		}
	}
}

// accessValues lists every string value of r's exodus.
func accessValues(r *accessExodus) []string {
	var out []string

	for _, e := range r.exodus {
		for _, v := range e {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}

	return out
}
