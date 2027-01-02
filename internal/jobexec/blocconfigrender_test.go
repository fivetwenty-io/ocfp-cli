package jobexec

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

const renderFile = `# a comment with hunter2-comment
pve:
  password: hunter2-toplevel
tailscale:
  enabled: true
blocs:
  lab:
    provider: pve # hunter2-trailing
    nodes: [pve1, pve2]
    api_endpoint: https://root:hunter2-url@pve.example:8006/api2/json
    cpi_host: pve.example
    token_secret: hunter2-token
    auth_token: hunter2-auth
    password: hunter2-password
    my_note:
      hunter2-key: hunter2-nested
    network:
      cidr: 10.0.0.0/16
      dns: [10.0.0.1]
      shared: hunter2-unknown
      subnets:
        - name: a
          cidr: 10.0.1.0/24
          psk: hunter2-list
    bastion:
      flavor: m1.small
      user_data: hunter2-userdata
      keys:
        default: hunter2-bastionkey
      ocfp_cli:
        source: https://host.example/get?token=hunter2-query
        version: "1.2.3"
        trust: hunter2-trust
      worker:
        enrollment: hunter2-enroll
    deployments:
      url: deploy:hunter2-scp@git.example:org/repo
      bosh: release
      vault: hunter2-scalar
      cf:
        mode: dev
        kit_branch: main
        params: {admin_password: hunter2-param}
    cloudflare:
      zone: example.com
      api_token: hunter2-cf
      origin_server_name: |
        -----BEGIN RSA PRIVATE KEY-----
        hunter2-pem
    keys:
      mgmt: hunter2-statekey
  other:
    provider: aws
    region: hunter2-otherbloc
`

func writeRenderFile(t *testing.T, body string) string {
	t.Helper()

	dir := t.TempDir()
	t.Chdir(dir)

	path := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestRenderBlocDefinitionShowsOnlyWhatItKnowsIsNotSecret(t *testing.T) {
	got, err := RenderBlocDefinition(writeRenderFile(t, renderFile), "lab")
	if err != nil {
		t.Fatal(err)
	}

	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(b), "hunter2") {
		t.Fatalf("a secret is in the answer: %s", b)
	}

	for _, want := range []string{"provider: pve", "- pve1", "cpi_host: pve.example", "cidr: 10.0.0.0/16", "name: a", "flavor: m1.small", "version: 1.2.3", "bosh: release", "mode: dev", "kit_branch: main", "zone: example.com", "token_secret: masked"} {
		if !strings.Contains(got.YAML, want) {
			t.Errorf("yaml lacks %q:\n%s", want, got.YAML)
		}
	}

	for _, want := range []string{
		"api_endpoint", "token_secret", "auth_token", "password", "my_note", "network.shared", "network.subnets[0].psk",
		"bastion.user_data", "bastion.keys", "bastion.ocfp_cli.source", "bastion.ocfp_cli.trust", "bastion.worker",
		"deployments.url", "deployments.vault", "deployments.cf.params", "cloudflare.api_token", "cloudflare.origin_server_name", "keys",
	} {
		if !slices.Contains(got.Masked, want) {
			t.Errorf("masked lacks %q: %v", want, got.Masked)
		}
	}

	if !slices.IsSorted(got.Masked) || !slices.Equal(got.LeftOut, []string{"pve", "tailscale"}) {
		t.Errorf("masked %v, leftOut %v", got.Masked, got.LeftOut)
	}

	if got.Format != BlocRenderFormat || got.Bloc != "lab" {
		t.Errorf("got format %d, bloc %q", got.Format, got.Bloc)
	}
}

func TestRenderBlocDefinitionRefuses(t *testing.T) {
	big := "blocs:\n  lab:\n    nodes:\n" + strings.Repeat("      - a-node-with-a-long-name\n", 10000)

	cases := map[string]struct {
		body, bloc string
		want       error
	}{
		"a bloc the file lacks": {body: renderFile, bloc: "none", want: config.ErrBlocNotDefined},
		"an empty entry":        {body: "blocs:\n  lab:\n", bloc: "lab", want: config.ErrBlocDefinitionEmpty},
		"a broken file":         {body: "blocs:\n  lab:\n    password: hunter2\n   bad: [\n", bloc: "lab", want: config.ErrBlocFileUnreadable},
		"too large an entry":    {body: big, bloc: "lab", want: ErrBlocRenderTooLarge},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := RenderBlocDefinition(writeRenderFile(t, tc.body), tc.bloc)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}

			if strings.Contains(err.Error(), "hunter2") {
				t.Fatalf("the error quotes the file: %v", err)
			}
		})
	}

	if !strings.Contains(ErrBlocRenderTooLarge.Error(), "BLOC_CONFIG_TOO_LARGE") {
		t.Error("the refusal does not name its code")
	}
}

// A secret under any top-level key the render does not show must not get
// out, whatever its form, and a new config field joins this test by itself.
func TestRenderBlocDefinitionNeverPrintsAMaskedTopLevelKeysValue(t *testing.T) {
	const secret = "hunter2-S3cr3t"

	var hidden []string

	for _, f := range reflect.VisibleFields(reflect.TypeFor[config.Config]()) {
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name != "" && name != "-" && shownKeys.keys[name] == nil {
			hidden = append(hidden, name)
		}
	}

	for _, must := range []string{"auth_token", "token_secret", "password", "client_secret", "secret_access_key", "session_token", "service_account_json", "service_account_token", "access_key_id", "keys", "jumpbox", "users", "s3"} {
		if !slices.Contains(hidden, must) {
			t.Errorf("%s is not among the hidden keys %v", must, hidden)
		}
	}

	hidden = append(hidden, "a_key_ocfp_has_never_heard_of")

	forms := map[string]string{
		"value":   " " + secret + "\n",
		"list":    "\n      - " + secret + "\n",
		"map":     "\n      inner: " + secret + "\n",
		"map key": "\n      " + secret + ": x\n",
	}

	for form, text := range forms {
		body := "blocs:\n  lab:\n    provider: pve\n"
		for _, key := range hidden {
			body += "    " + key + ":" + text
		}

		for _, top := range []string{"pve", "tailscale", "cloudflare", "ingress", "another_top_key"} {
			body += top + ":\n  password: " + secret + "\n"
		}

		got, err := RenderBlocDefinition(writeRenderFile(t, body), "lab")
		if err != nil {
			t.Fatalf("%s: %v", form, err)
		}

		b, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(string(b), "hunter2") {
			t.Errorf("%s: a secret is in the answer: %s", form, b)
		}

		// The same file is refused for a bloc it lacks and once it is broken.
		for name, bad := range map[string]struct{ body, bloc string }{
			"no bloc": {body: body, bloc: "none"},
			"broken":  {body: body + "  - [" + secret + "\n", bloc: "lab"},
		} {
			_, err := RenderBlocDefinition(writeRenderFile(t, bad.body), bad.bloc)
			if err == nil || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("%s, %s: got %v", form, name, err)
			}
		}
	}
}

// The unreadable-file message sends nobody to a command: ocfp has none that
// says why a file does not parse, and a parse error quotes its lines.
func TestUnreadableConfigMessagesNameNoCommand(t *testing.T) {
	_, err := RenderBlocDefinition(writeRenderFile(t, "blocs: [\n"), "lab")

	d, derr := ReadBlocDefinition(writeRenderFile(t, "blocs: [\n"), "lab")
	if err == nil || derr != nil || len(d.Problems) != 1 {
		t.Fatalf("got %v, %v, %+v", err, derr, d.Problems)
	}

	for _, msg := range []string{err.Error(), d.Problems[0].Message} {
		if strings.Contains(msg, "ocfp config") || !strings.Contains(msg, "valid YAML") {
			t.Errorf("message %q", msg)
		}
	}
}

// The path of a CA file is no secret, and an operator has to see it to know
// which certificate counts.
func TestTheCAFileIsShown(t *testing.T) {
	t.Parallel()

	if shownKeys.keys["api_ca_file"] == nil {
		t.Error("api_ca_file is masked")
	}
}
