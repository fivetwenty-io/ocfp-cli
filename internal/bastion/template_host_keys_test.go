package bastion

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
	"github.com/fivetwenty-io/ocfp-cli/internal/guestboot"
)

// templateLine is an authorized_keys line for key with the comment
// cloud-init writes on a template's seed boot.
func templateLine(key gossh.PublicKey) string {
	return strings.TrimSpace(authorizedLine(key)) + " root@ubuntu-resolute-bastion-template\n"
}

func TestTemplateHostKeyComment(t *testing.T) {
	t.Parallel()

	for comment, want := range map[string]bool{
		"root@ubuntu-resolute-bastion-template": true,
		"root@ubuntu-noble-bastion-template":    true,
		"root@UBUNTU-NOBLE-TEMPLATE":            true,
		"ubuntu-noble-template":                 true,
		"root@ocfp-pve-lab-mgmtdir":             false,
		guestboot.HostKeyComment:                false,
		"root@templates-host":                   false,
		"":                                      false,
	} {
		if got := templateHostKeyComment(comment); got != want {
			t.Errorf("templateHostKeyComment(%q) = %v, want %v", comment, got, want)
		}
	}
}

func TestTemplateHostKeysFindsOnlyTemplateKeys(t *testing.T) {
	t.Parallel()

	template := testEd25519Signer(t, 40).PublicKey()
	own := testEd25519Signer(t, 41).PublicKey()

	output := templateLine(template) +
		strings.TrimSpace(authorizedLine(own)) + " root@ocfp-pve-lab-alpha\n" +
		"not a key\n"

	got := templateHostKeys(output)
	if len(got) != 1 || got[0] != gossh.FingerprintSHA256(template) {
		t.Fatalf("templateHostKeys = %q, want only the template key", got)
	}

	if got := templateHostKeys(strings.TrimSpace(authorizedLine(own)) + " root@ocfp-pve-lab-alpha\n"); len(got) != 0 {
		t.Fatalf("templateHostKeys flagged the bastion's own key: %q", got)
	}
}

// A bastion cloned from a template built before the seed removed its host
// keys presents the template's keys, which every other clone shares. The
// phase replaces them on the bastion, proves the new key, trusts it in
// known_hosts in place of the template's, and records the new key, all
// before anything else reads the key and with no operator step.
func TestRecordBastionHostKeyReplacesTemplateKeys(t *testing.T) {
	t.Parallel()

	template := testEd25519Signer(t, 42)
	fresh := testEd25519Signer(t, 43)
	address := startHostKeyServer(t, fresh)

	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(knownHosts, []byte(knownhosts.Line([]string{address}, template.PublicKey())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	session := &hostKeySession{
		accepted: template.PublicKey(),
		scan:     &ssh.CommandResult{ExitCode: 0, Stdout: templateLine(template.PublicKey())},
		result:   &ssh.CommandResult{ExitCode: 0, Stdout: authorizedLine(fresh.PublicKey())},
	}

	m := newHostKeyManager(session, address, false)
	m.knownHostsFile = func() (string, error) { return knownHosts, nil }

	if err := m.recordBastionHostKey(t.Context()); err != nil {
		t.Fatal(err)
	}

	scripts := session.scripts()
	if len(scripts) != 2 {
		t.Fatalf("scripts = %d, want the replacement and then the record", len(scripts))
	}

	if !strings.Contains(scripts[0], "ssh-keygen") {
		t.Fatal("the first script does not generate new host keys")
	}

	if !strings.Contains(scripts[1], gossh.FingerprintSHA256(fresh.PublicKey())) ||
		strings.Contains(scripts[1], gossh.FingerprintSHA256(template.PublicKey())) {
		t.Fatal("the record script does not carry only the new key's fingerprint")
	}

	data, err := os.ReadFile(knownHosts) // #nosec G304 -- test temp file
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Contains(data, []byte(strings.TrimSpace(string(gossh.MarshalAuthorizedKey(fresh.PublicKey()))))) ||
		bytes.Contains(data, []byte(strings.TrimSpace(string(gossh.MarshalAuthorizedKey(template.PublicKey()))))) {
		t.Fatalf("known_hosts does not trust the new key in place of the template's:\n%s", data)
	}
}

// A bastion whose keys are its own is left alone: the keys are checked,
// nothing is generated, and the accepted key is recorded as before.
func TestRecordBastionHostKeyLeavesItsOwnKeysAlone(t *testing.T) {
	t.Parallel()

	own := testEd25519Signer(t, 44).PublicKey()
	session := &hostKeySession{
		accepted: own,
		scan:     &ssh.CommandResult{ExitCode: 0, Stdout: strings.TrimSpace(authorizedLine(own)) + " root@ocfp-pve-lab-alpha\n"},
	}

	if err := newHostKeyManager(session, "", false).recordBastionHostKey(t.Context()); err != nil {
		t.Fatal(err)
	}

	scripts := session.scripts()
	if len(scripts) != 1 || strings.Contains(scripts[0], "ssh-keygen") {
		t.Fatal("a bastion with its own keys had them replaced")
	}
}

// A host key scan that fails, or a replacement that fails, records nothing.
func TestRecordBastionHostKeyRefusesWhenTheTemplateCheckFails(t *testing.T) {
	t.Parallel()

	template := testEd25519Signer(t, 45).PublicKey()

	for name, tc := range map[string]struct {
		session *hostKeySession
		code    string
	}{
		"scan fails": {
			session: &hostKeySession{accepted: template, scan: &ssh.CommandResult{ExitCode: 1}},
			code:    CodeBastionHostKeyReadFailed,
		},
		"replacement fails": {
			session: &hostKeySession{
				accepted:  template,
				scan:      &ssh.CommandResult{ExitCode: 0, Stdout: templateLine(template)},
				scriptErr: os.ErrPermission,
			},
			code: CodeBastionHostKeyRegenerateFailed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := newHostKeyManager(tc.session, "", false).recordBastionHostKey(t.Context())
			assertHostKeyCode(t, err, tc.code)

			for _, script := range tc.session.scripts() {
				if strings.Contains(script, "BASTION_HOST_KEY_FINGERPRINT=") {
					t.Fatal("a refusal ran the record script")
				}
			}
		})
	}
}

// runRegenerateScript runs the replacement script's body against etc in
// place of /etc/ssh and store in place of the data disk's key store, with
// the real ssh-keygen and stubs for sshd and systemctl.
func runRegenerateScript(t *testing.T, etc, store string) string {
	t.Helper()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}

	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen is not installed")
	}

	stubs := t.TempDir()
	for _, name := range []string{"sshd", "systemctl"} {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!"+bash+"\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.Command(bash)
	cmd.Stdin = strings.NewReader(hostKeyRegenerateBody(etc, store))
	cmd.Env = []string{"PATH=" + stubs + string(os.PathListSeparator) + os.Getenv("PATH")}

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("replacement script: %v\n%s", err, out)
	}

	return string(out)
}

// runDatasetRestore runs ocfp-dataset's host key section, the restore every
// boot performs, against etc in place of /etc/ssh with sysdir as the data
// disk's system directory.
func runDatasetRestore(t *testing.T, etc, sysdir string) {
	t.Helper()

	start := strings.Index(guestboot.DatasetScript, "generate_host_keys() {")
	end := strings.Index(guestboot.DatasetScript, "\npersist_host_keys\n")

	if start < 0 || end < start {
		t.Fatal("the dataset script has no host key section")
	}

	section := strings.ReplaceAll(guestboot.DatasetScript[start:end+len("\npersist_host_keys\n")], "/etc/ssh", etc)

	cmd := exec.Command("bash")
	cmd.Stdin = strings.NewReader("set -uo pipefail\nlog() { :; }\nSYSDIR=" + sysdir + "\n" + section)

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dataset restore: %v\n%s", err, out)
	}
}

func writeKeyFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func readKeyFiles(t *testing.T, dir string) map[string]string {
	t.Helper()

	matches, err := filepath.Glob(filepath.Join(dir, "ssh_host_*"))
	if err != nil {
		t.Fatal(err)
	}

	files := map[string]string{}

	for _, path := range matches {
		data, err := os.ReadFile(path) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatal(err)
		}

		files[filepath.Base(path)] = string(data)
	}

	return files
}

// The data disk keeps a copy of the host keys, and ocfp-dataset restores it
// over /etc/ssh at every boot. Replacing only /etc/ssh would therefore have
// the next boot bring the template's keys back. The replacement writes the
// new keys to both places, removes every template key file from both, and a
// restore afterwards yields the new keys.
func TestHostKeyRegenerateScriptReplacesTheDataDiskCopy(t *testing.T) {
	t.Parallel()

	template := map[string]string{
		"ssh_host_ed25519_key":     "template private\n",
		"ssh_host_ed25519_key.pub": templateLine(testEd25519Signer(t, 46).PublicKey()),
		"ssh_host_dsa_key":         "template dsa\n",
		"ssh_host_dsa_key.pub":     "template dsa pub\n",
	}

	etc, sysdir := t.TempDir(), t.TempDir()
	store := filepath.Join(sysdir, "ssh")

	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}

	writeKeyFiles(t, etc, template)
	writeKeyFiles(t, store, template)

	out := runRegenerateScript(t, etc, store)

	live := readKeyFiles(t, etc)
	stored := readKeyFiles(t, store)

	for _, files := range []map[string]string{live, stored} {
		if _, ok := files["ssh_host_dsa_key"]; ok {
			t.Errorf("a template key type that was not regenerated survived:\n%s", out)
		}

		for name, content := range template {
			if files[name] == content {
				t.Errorf("%s still holds the template's key:\n%s", name, out)
			}
		}
	}

	for name, content := range live {
		if stored[name] != content {
			t.Errorf("%s on the data disk differs from the live key", name)
		}
	}

	if !strings.HasSuffix(strings.TrimSpace(live["ssh_host_ed25519_key.pub"]), " "+guestboot.HostKeyComment) {
		t.Errorf("the new key does not carry %q: %q", guestboot.HostKeyComment, live["ssh_host_ed25519_key.pub"])
	}

	if templateHostKeys(live["ssh_host_ed25519_key.pub"]) != nil {
		t.Error("the new key would be flagged as a template key")
	}

	// The next boot's restore, onto a clone that still carries the
	// template's keys, brings back the new keys and never the template's.
	next := t.TempDir()
	writeKeyFiles(t, next, template)
	runDatasetRestore(t, next, sysdir)

	restored := readKeyFiles(t, next)
	for name, content := range live {
		if restored[name] != content {
			t.Errorf("after a reboot %s is not the replacement key", name)
		}
	}

	if restored["ssh_host_ed25519_key.pub"] == template["ssh_host_ed25519_key.pub"] {
		t.Error("after a reboot the ed25519 key is the template's again")
	}
}

// A bastion with no data disk has no store to update, and the replacement
// still succeeds.
func TestHostKeyRegenerateScriptWithoutADataDisk(t *testing.T) {
	t.Parallel()

	etc := t.TempDir()
	writeKeyFiles(t, etc, map[string]string{"ssh_host_ed25519_key": "template\n"})

	runRegenerateScript(t, etc, filepath.Join(t.TempDir(), "missing", "ssh"))

	if readKeyFiles(t, etc)["ssh_host_ed25519_key"] == "template\n" {
		t.Error("the template key was not replaced")
	}
}

func TestHostKeyStorePath(t *testing.T) {
	t.Parallel()

	m := newMinimalManager(newBaseConfig("lab", "pve"))
	if got := m.hostKeyStore(); got != "/data/system/ssh" {
		t.Errorf("default store = %q", got)
	}

	m.config.Bastion.Data.Mountpoint = "/srv/ocfp/"
	if got := m.hostKeyStore(); got != "/srv/ocfp/system/ssh" {
		t.Errorf("configured store = %q", got)
	}
}
