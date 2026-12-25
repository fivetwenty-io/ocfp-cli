package jobexec_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
)

// envFixture writes a deployments directory in a temporary directory, with
// one deployment "bosh" under git.
func envFixture(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	dir := filepath.Join(root, "bosh")

	writeFixture(t, filepath.Join(dir, ".genesis", "config"), "x: 1\n")
	writeFixture(t, filepath.Join(dir, "lab.yml"), "---\nkit:\n  features: [proxmox]\nparams:\n  network: base\n  size: small\n")
	writeFixture(t, filepath.Join(dir, "lab-mgmt.yml"), "---\ngenesis:\n  env: lab-mgmt\nparams:\n  size: large # keep me\n  admin_password: hunter2hunter2\n  token: (( vault \"secret/lab:token\" ))\n")
	writeFixture(t, filepath.Join(dir, "ops", "proxmox.yml"), "---\nparams:\n  cpi: pve\n")

	gitFixture(t, dir, "init", "-q", "-b", "main")
	gitFixture(t, dir, "add", "-A")
	gitFixture(t, dir, "commit", "-q", "-m", "First")

	return root
}

func writeFixture(t *testing.T, path, body string) {
	t.Helper()

	err := os.MkdirAll(filepath.Dir(path), 0o750)
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
}

func gitFixture(t *testing.T, dir string, args ...string) {
	t.Helper()

	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Op", "-c", "user.email=op@invalid", "-c", "commit.gpgsign=false"}, args...)...)

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func envCode(t *testing.T, err error) string {
	t.Helper()

	code := jobexec.EnvFileCode(err)
	if code == "" {
		t.Fatalf("want a coded refusal, got %v", err)
	}

	return code
}

func TestEnvFilesListNamesFilesAndTheirState(t *testing.T) {
	t.Parallel()

	root := envFixture(t)
	writeFixture(t, filepath.Join(root, "bosh", "lab-new.yml"), "a: 1\n")

	err := os.Symlink("lab.yml", filepath.Join(root, "bosh", "lab-link.yml"))
	if err != nil {
		t.Fatal(err)
	}

	list, err := jobexec.EnvFiles{Root: root}.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]string{}
	for _, f := range list.Files {
		got[f.Path] = f.Kind + "/" + f.State
	}

	want := map[string]string{
		"bosh/lab.yml":         "env/clean",
		"bosh/lab-mgmt.yml":    "env/clean",
		"bosh/lab-new.yml":     "env/untracked",
		"bosh/lab-link.yml":    "link/",
		"bosh/ops/proxmox.yml": "ops/clean",
	}
	for path, state := range want {
		if got[path] != state {
			t.Errorf("%s = %q, want %q", path, got[path], state)
		}
	}

	if len(got) != len(want) {
		t.Errorf("listed %v", got)
	}
}

func TestEnvFilesReadMasksLiteralSecrets(t *testing.T) {
	t.Parallel()

	got, err := jobexec.EnvFiles{Root: envFixture(t)}.Read(context.Background(), jobexec.EnvFileRequest{Path: "bosh/lab-mgmt.yml"})
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(got.Content, "hunter2") {
		t.Fatal("the literal secret left the host")
	}

	for _, want := range []string{`admin_password: "[redacted]"`, "size: large # keep me", `(( vault "secret/lab:token" ))`} {
		if !strings.Contains(got.Content, want) {
			t.Errorf("content lacks %q:\n%s", want, got.Content)
		}
	}

	if got.Masked != 1 || !strings.HasPrefix(got.SHA256, "sha256:") || got.State != "clean" || got.Withheld {
		t.Errorf("got %+v", got)
	}
}

func TestEnvFilesMaskingLeavesNoSecret(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3tvalue"

	for name, body := range map[string]string{
		"flow":      "params: {password: " + secret + "}\n",
		"block":     "params:\n  private_key: |\n    " + secret + "\n    more\n",
		"subtree":   "credentials:\n  user: " + secret + "\n",
		"list":      "tokens:\n- " + secret + "\n",
		"anchor":    "a: &x " + secret + "\npassword: *x\n",
		"comment":   "a: 1\n# password: " + secret + "\n",
		"trailing":  "a: 1 # token=" + secret + "\n",
		"url":       "a: https://u:" + secret + "@host/x\n",
		"default":   "password: (( grab params.x || \"" + secret + "\" ))\n",
		"concat":    "password: (( concat \"" + secret + "\" ))\n",
		"quoted":    "password: \"" + secret + "\n  tail\"\n",
		"plainwrap": "password:\n  " + secret + "\n",
		"noparse":   "password: " + secret + "\n\t: [\n",
		"copy":      "password: " + secret + "\nother: " + secret + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := envFixture(t)
			writeFixture(t, filepath.Join(root, "bosh", "x.yml"), body)

			got, err := jobexec.EnvFiles{Root: root}.Read(context.Background(), jobexec.EnvFileRequest{Path: "bosh/x.yml"})
			if err != nil {
				t.Fatal(err)
			}

			if strings.Contains(got.Content, secret) {
				t.Errorf("leaked:\n%s", got.Content)
			}
		})
	}
}

func TestEnvFilesReadRefusesPathsOutsideTheRepository(t *testing.T) {
	t.Parallel()

	root := envFixture(t)
	outside := t.TempDir()
	writeFixture(t, filepath.Join(outside, "x.yml"), "a: 1\n")

	for link, target := range map[string]string{
		filepath.Join(root, "bosh", "out.yml"): filepath.Join(outside, "x.yml"),
		filepath.Join(root, "linked"):          filepath.Join(root, "bosh"),
	} {
		err := os.Symlink(target, link)
		if err != nil {
			t.Fatal(err)
		}
	}

	writeFixture(t, filepath.Join(root, "bosh", "big.yml"), "a: "+strings.Repeat("x", jobexec.EnvFileMaxBytes)+"\n")

	e := jobexec.EnvFiles{Root: root}

	for path, want := range map[string]string{
		"../x.yml":             "ENVFILE_PATH_INVALID",
		"/etc/passwd":          "ENVFILE_PATH_INVALID",
		"bosh/../bosh/lab.yml": "ENVFILE_PATH_INVALID",
		"bosh/.genesis/config": "ENVFILE_PATH_INVALID",
		"bosh/dev/x.yml":       "ENVFILE_PATH_INVALID",
		"bosh/out.yml":         "ENVFILE_LINKED",
		"linked/lab.yml":       "ENVFILE_LINKED",
		"bosh/absent.yml":      "ENVFILE_NOT_FOUND",
		"nodeploy/lab.yml":     "ENVFILE_NOT_FOUND",
		"bosh/big.yml":         "ENVFILE_TOO_LARGE",
	} {
		_, err := e.Read(context.Background(), jobexec.EnvFileRequest{Path: path})
		if got := envCode(t, err); got != want {
			t.Errorf("Read(%q) = %s, want %s", path, got, want)
		}
	}
}

func TestEnvFilesHistoryShowsMaskedChanges(t *testing.T) {
	t.Parallel()

	root := envFixture(t)
	dir := filepath.Join(root, "bosh")
	path := filepath.Join(dir, "lab-mgmt.yml")

	body, err := os.ReadFile(path) //nolint:gosec // a fixture
	if err != nil {
		t.Fatal(err)
	}

	writeFixture(t, path, strings.Replace(string(body), "hunter2hunter2", "correcthorse", 1))
	gitFixture(t, dir, "commit", "-q", "-am", "Rotate")

	e := jobexec.EnvFiles{Root: root}

	log, err := e.Log(context.Background(), jobexec.EnvFileRequest{Path: "bosh/lab-mgmt.yml"})
	if err != nil {
		t.Fatal(err)
	}

	if !log.Tracked || len(log.Commits) != 2 || log.Commits[0].Subject != "Rotate" || log.Commits[0].Author != "Op" {
		t.Fatalf("log = %+v", log)
	}

	got, err := e.Read(context.Background(), jobexec.EnvFileRequest{Path: "bosh/lab-mgmt.yml", Rev: log.Commits[0].SHA})
	if err != nil {
		t.Fatal(err)
	}

	if !got.MaskedChanged || strings.Contains(got.Content+got.Previous, "correcthorse") || strings.Contains(got.Content+got.Previous, "hunter2") {
		t.Errorf("got %+v", got)
	}

	first, err := e.Read(context.Background(), jobexec.EnvFileRequest{Path: "bosh/lab-mgmt.yml", Rev: log.Commits[1].SHA})
	if err != nil || first.Previous != "" {
		t.Errorf("first = %+v, %v", first, err)
	}

	_, err = e.Read(context.Background(), jobexec.EnvFileRequest{Path: "bosh/lab-mgmt.yml", Rev: "HEAD"})
	if code := envCode(t, err); code != "ENVFILE_REV_INVALID" {
		t.Errorf("code = %s", code)
	}
}

func TestEnvFilesParamsFollowTheInheritanceChain(t *testing.T) {
	t.Parallel()

	got, err := jobexec.EnvFiles{Root: envFixture(t)}.Params(context.Background(), jobexec.EnvFileRequest{Deployment: "bosh", Env: "lab-mgmt"})
	if err != nil {
		t.Fatal(err)
	}

	params := map[string]string{}
	for _, p := range got.Params {
		params[p.Key] = p.Value + " @ " + p.File
	}

	for key, want := range map[string]string{
		"network":        "base @ bosh/lab.yml",
		"size":           "large @ bosh/lab-mgmt.yml",
		"cpi":            "pve @ bosh/ops/proxmox.yml",
		"admin_password": "[redacted] @ bosh/lab-mgmt.yml",
	} {
		if params[key] != want {
			t.Errorf("%s = %q, want %q", key, params[key], want)
		}
	}

	if len(got.Chain) != 2 || got.Chain[0] != "bosh/lab.yml" || len(got.Ops) != 1 {
		t.Errorf("chain %v ops %v", got.Chain, got.Ops)
	}
}

func TestEnvFilesReadKeepsReferencesByteForByte(t *testing.T) {
	t.Parallel()

	const body = `---
genesis:
  env: lab
  secrets_path: lab/bosh   # where the secrets are
kit:
  features:
    - proxmox
params:
  credentials:
    user: (( vault meta.vault "/creds:user" ))
    password: (( vault meta.vault "/creds:password" ))

  api_token: (( grab params.token ))
  client_secret: ((client_secret))
  ca_cert: |
    -----BEGIN CERTIFICATE-----
    abcd
    -----END CERTIFICATE-----
  url: https://example.invalid/path
`

	root := envFixture(t)
	writeFixture(t, filepath.Join(root, "bosh", "x.yml"), body)

	got, err := jobexec.EnvFiles{Root: root}.Read(context.Background(), jobexec.EnvFileRequest{Path: "bosh/x.yml"})
	if err != nil {
		t.Fatal(err)
	}

	if got.Content != body || got.Masked != 0 || got.Withheld {
		t.Errorf("masked %d, withheld %v:\n%s", got.Masked, got.Withheld, got.Content)
	}
}

// TestEnvFilesReadShowsAFileWithAKeyUnderASecretKey checks that a private
// key block under a secret key is masked and does not withhold the file.
func TestEnvFilesReadShowsAFileWithAKeyUnderASecretKey(t *testing.T) {
	t.Parallel()

	root := envFixture(t)
	writeFixture(t, filepath.Join(root, "bosh", "lab-key.yml"),
		"params:\n  private_key: |\n    -----BEGIN RSA PRIVATE KEY-----\n    MIIfakefakefake\n    -----END RSA PRIVATE KEY-----\n  size: small\n")

	got, err := jobexec.EnvFiles{Root: root}.Read(context.Background(), jobexec.EnvFileRequest{Path: "bosh/lab-key.yml"})
	if err != nil {
		t.Fatal(err)
	}

	if got.Withheld || !strings.Contains(got.Content, "size: small") || strings.Contains(got.Content, "MIIfake") {
		t.Fatalf("withheld %t, content %q", got.Withheld, got.Content)
	}
}

// TestEnvFilesHistoryMasksAKeyBlock checks that no line of a private key
// block is shown in a file, in either side of a change to it, or in its
// params, under a secret key and under any other key.
func TestEnvFilesHistoryMasksAKeyBlock(t *testing.T) {
	t.Parallel()

	block := func(body string) string {
		return "    -----BEGIN RSA PRIVATE KEY-----\n    " + body + "one\n\n    " + body +
			"two\n    -----END RSA PRIVATE KEY-----\n"
	}
	file := func(body string) string {
		return "params:\n  private_key: |\n" + block(body) + "  bundle: |\n" + block(body) + "  size: small\n"
	}

	root := envFixture(t)
	dir := filepath.Join(root, "bosh")
	path := filepath.Join(dir, "lab-key.yml")

	writeFixture(t, path, file("MIIold"))
	gitFixture(t, dir, "add", "lab-key.yml")
	gitFixture(t, dir, "commit", "-q", "-m", "Add key")
	writeFixture(t, path, file("MIInew"))
	gitFixture(t, dir, "commit", "-q", "-am", "Rotate key")

	e := jobexec.EnvFiles{Root: root}
	req := jobexec.EnvFileRequest{Path: "bosh/lab-key.yml"}

	log, err := e.Log(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}

	now, err := e.Read(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}

	req.Rev = log.Commits[0].SHA

	change, err := e.Read(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}

	params, err := e.Params(context.Background(), jobexec.EnvFileRequest{Deployment: "bosh", Env: "lab-key"})
	if err != nil {
		t.Fatal(err)
	}

	if now.Withheld || change.Withheld || !change.MaskedChanged ||
		!strings.Contains(change.Content, "size: small") || !strings.Contains(change.Previous, "size: small") {
		t.Fatalf("now %+v change %+v", now, change)
	}

	shown := now.Content + change.Content + change.Previous + fmt.Sprintf("%+v", params)
	if strings.Contains(shown, "MII") {
		t.Errorf("a key block is shown:\n%s", shown)
	}
}
