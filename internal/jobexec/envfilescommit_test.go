package jobexec_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

const (
	secretFile = "bosh/lab-mgmt.yml"
	secretText = "---\ngenesis:\n  env: lab-mgmt\nparams:\n  size: large # keep me\n" +
		"  admin_password: hunter2hunter2\n  token: (( vault \"secret/lab:token\" ))\n" +
		"  ssh_private_key: |\n    -----BEGIN RSA PRIVATE KEY-----\n    MIIfakefakefake\n\n    morefakefake\n    -----END RSA PRIVATE KEY-----\n" +
		"users:\n- name: a\n  password: alpha-secret-1\n- name: b\n  password: bravo-secret-2\n"
)

var fixtureSecrets = []string{"hunter2hunter2", "MIIfakefakefake", "morefakefake", "alpha-secret-1", "bravo-secret-2"}

func commitFixture(t *testing.T) (jobexec.EnvFiles, jobexec.EnvFileContent) {
	t.Helper()

	root := envFixture(t)
	writeFixture(t, filepath.Join(root, "bosh", "lab-mgmt.yml"), secretText)
	gitFixture(t, filepath.Join(root, "bosh"), "commit", "-q", "-am", "Secrets")

	e := jobexec.EnvFiles{Root: root}

	read, err := e.Read(context.Background(), jobexec.EnvFileRequest{Path: secretFile})
	if err != nil {
		t.Fatal(err)
	}

	if read.Withheld {
		t.Fatal("a key block under a secret key withholds the file")
	}

	for _, s := range fixtureSecrets {
		if strings.Contains(read.Content, s) {
			t.Fatalf("the read shows the literal %q", s)
		}
	}

	return e, read
}

func commitRequest(read jobexec.EnvFileContent, content string) jobexec.EnvFileCommitRequest {
	return jobexec.EnvFileCommitRequest{
		Path: read.Path, Base: read.SHA256, Subject: "Grow the lab", Author: "u-123", Content: []byte(content),
	}
}

func fileText(t *testing.T, e jobexec.EnvFiles, p string) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(e.Root, p))
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func gitOut(t *testing.T, e jobexec.EnvFiles, args ...string) string {
	t.Helper()

	out, err := exec.Command("git", append([]string{"-C", filepath.Join(e.Root, "bosh")}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}

	return strings.TrimSpace(string(out))
}

func TestEnvFilesCommitRestoresMaskedValues(t *testing.T) {
	t.Parallel()

	e, read := commitFixture(t)

	got, err := e.Commit(context.Background(), commitRequest(read, strings.Replace(read.Content, "size: large", "size: xlarge", 1)))
	if err != nil {
		t.Fatal(err)
	}

	want := strings.Replace(secretText, "size: large", "size: xlarge", 1)
	if text := fileText(t, e, secretFile); text != want {
		t.Fatalf("file:\n%s\nwant:\n%s", text, want)
	}

	if got.Commit != gitOut(t, e, "rev-parse", "HEAD") || got.SHA256 == read.SHA256 {
		t.Fatalf("answer %+v does not name the new commit and hash", got)
	}

	if log := gitOut(t, e, "log", "-1", "--format=%an|%ae|%cn|%s"); log != "cosmos user u-123||ocfp|Grow the lab" {
		t.Fatalf("commit is %q", log)
	}

	if st := gitOut(t, e, "status", "--porcelain"); st != "" {
		t.Fatalf("the repository is left dirty: %q", st)
	}
}

func TestEnvFilesCommitRefuses(t *testing.T) {
	t.Parallel()

	edit := func(old, repl string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, repl, 1) }
	}

	for name, tc := range map[string]struct {
		edit    func(string) string
		request func(*jobexec.EnvFileCommitRequest)
		code    string
	}{
		"a stale base":         {request: func(r *jobexec.EnvFileCommitRequest) { r.Base = strings.Repeat("0", 64) }, code: "ENVFILE_CHANGED"},
		"nothing changed":      {edit: edit("", ""), code: "ENVFILE_UNCHANGED"},
		"a new literal secret": {edit: edit("size: large", "size: large\n  api_token: fresh-literal-9"), code: "ENVFILE_SECRET_LITERAL"},
		"a literal in a flow map": {
			edit: edit("size: large", "size: large\n  extra: {password: fresh-literal-9}"), code: "ENVFILE_SECRET_LITERAL",
		},
		"a literal in a comment": {edit: edit("# keep me", "# password: fresh-literal-9"), code: "ENVFILE_SECRET_LITERAL"},
		"a mask on a new key":    {edit: edit("size: large", "size: large\n  other_password: \"[redacted]\""), code: "ENVFILE_MASK_UNMATCHED"},
		"a mask moved to a renamed key": {
			edit: edit("admin_password:", "root_password:"), code: "ENVFILE_MASK_UNMATCHED",
		},
		"a copied mask": {
			edit: edit("- name: b\n  password: \"[redacted]\"", "- name: b\n  password: \"[redacted]\"\n- name: c\n  password: \"[redacted]\""),
			code: "ENVFILE_MASK_UNMATCHED",
		},
		"yaml that does not parse": {edit: edit("params:", "params: ["), code: "ENVFILE_UNPARSEABLE"},
		"a secret in the subject": {
			edit: edit("large", "xlarge"), request: func(r *jobexec.EnvFileCommitRequest) { r.Subject = "password=fresh-literal-9" },
			code: "ENVFILE_SUBJECT_INVALID",
		},
		"a long subject": {
			edit: edit("large", "xlarge"), request: func(r *jobexec.EnvFileCommitRequest) { r.Subject = strings.Repeat("s", 49) },
			code: "ENVFILE_SUBJECT_INVALID",
		},
		"a path outside": {request: func(r *jobexec.EnvFileCommitRequest) { r.Path = "bosh/../x.yml" }, code: "ENVFILE_PATH_INVALID"},
		"a file too large": {
			edit: func(s string) string { return s + "# " + strings.Repeat("x", jobexec.EnvFileMaxBytes) + "\n" }, code: "ENVFILE_TOO_LARGE",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			e, read := commitFixture(t)

			content := read.Content
			if tc.edit != nil {
				content = tc.edit(content)
			}

			req := commitRequest(read, content)
			if tc.request != nil {
				tc.request(&req)
			}

			head := gitOut(t, e, "rev-parse", "HEAD")

			_, err := e.Commit(context.Background(), req)
			if code := envCode(t, err); code != tc.code {
				t.Fatalf("code %s, want %s", code, tc.code)
			}

			for _, s := range append([]string{"fresh-literal-9"}, fixtureSecrets...) {
				if strings.Contains(err.Error(), s) {
					t.Fatal("the refusal quotes a secret")
				}
			}

			if fileText(t, e, secretFile) != secretText || gitOut(t, e, "rev-parse", "HEAD") != head {
				t.Fatal("a refused commit changed the repository")
			}
		})
	}
}

func TestEnvFilesCommitAllowsDeletingAndKeepingMaskedLines(t *testing.T) {
	t.Parallel()

	e, read := commitFixture(t)

	content := strings.Replace(read.Content, "- name: a\n  password: \"[redacted]\"\n", "", 1)
	if content == read.Content {
		t.Fatalf("fixture masking changed:\n%s", read.Content)
	}

	_, err := e.Commit(context.Background(), commitRequest(read, content))
	if err != nil {
		t.Fatal(err)
	}

	want := strings.Replace(secretText, "- name: a\n  password: alpha-secret-1\n", "", 1)
	if text := fileText(t, e, secretFile); text != want {
		t.Fatalf("file:\n%s\nwant:\n%s", text, want)
	}
}

func TestEnvFilesCommitRefusesUncommittedChanges(t *testing.T) {
	t.Parallel()

	e, _ := commitFixture(t)
	writeFixture(t, filepath.Join(e.Root, secretFile), secretText+"extra: 1\n")

	read, err := e.Read(context.Background(), jobexec.EnvFileRequest{Path: secretFile})
	if err != nil {
		t.Fatal(err)
	}

	_, err = e.Commit(context.Background(), commitRequest(read, read.Content+"more: 2\n"))
	if code := envCode(t, err); code != "ENVFILE_UNCOMMITTED" {
		t.Fatalf("code %s", code)
	}
}

func TestEnvFilesCommitRestoresTheFileWhenAHookRefuses(t *testing.T) {
	t.Parallel()

	e, read := commitFixture(t)
	hook := filepath.Join(e.Root, "bosh", ".git", "hooks", "pre-commit")
	writeFixture(t, hook, "#!/bin/sh\necho hunter2hunter2 >&2\nexit 1\n")

	err := os.Chmod(hook, 0o700) //nolint:gosec // a hook git runs
	if err != nil {
		t.Fatal(err)
	}

	_, err = e.Commit(context.Background(), commitRequest(read, strings.Replace(read.Content, "large", "xlarge", 1)))
	if code := envCode(t, err); code != "ENVFILE_COMMIT_FAILED" {
		t.Fatalf("code %s", code)
	}

	if strings.Contains(err.Error(), "hunter2") {
		t.Fatal("the refusal carries the hook's output")
	}

	if fileText(t, e, secretFile) != secretText {
		t.Fatal("the file was not restored")
	}

	if st := gitOut(t, e, "status", "--porcelain"); st != "" {
		t.Fatalf("the repository is left dirty: %q", st)
	}
}
