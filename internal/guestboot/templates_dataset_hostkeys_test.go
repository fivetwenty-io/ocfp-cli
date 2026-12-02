package guestboot

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runHostKeyPersistence runs the dataset script's host key section against
// etc in place of /etc/ssh and sysdir in place of the data disk's system
// directory, with the real ssh-keygen. It returns the script's output.
func runHostKeyPersistence(t *testing.T, etc, sysdir string) string {
	t.Helper()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}

	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen is not installed")
	}

	start := strings.Index(DatasetScript, "generate_host_keys() {")
	end := strings.Index(DatasetScript, "\npersist_host_keys\n")

	if start < 0 || end < start {
		t.Fatal("the dataset script has no generate_host_keys and persist_host_keys section")
	}

	section := strings.ReplaceAll(DatasetScript[start:end+len("\npersist_host_keys\n")], "/etc/ssh", etc)
	script := "set -uo pipefail\nlog() { printf '%s\\n' \"$*\"; }\nSYSDIR=" + sysdir + "\n" + section

	cmd := exec.Command(bash)
	cmd.Stdin = strings.NewReader(script)

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("host key section: %v\n%s", err, out)
	}

	return string(out)
}

// hostKeyFiles reads every ssh_host_* file in dir by name.
func hostKeyFiles(t *testing.T, dir string) map[string]string {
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

// A new bastion boots from a template that carries no host keys, and its
// data disk is blank. The dataset unit runs before cloud-init, so it has to
// make the bastion's own keys itself, or the first save to the data disk
// finds nothing and a recycle before the next reboot loses the identity.
// The keys it makes are this bastion's alone and land in both places.
func TestDatasetScriptGeneratesKeysForANewBastion(t *testing.T) {
	t.Parallel()

	etc, sysdir := t.TempDir(), t.TempDir()

	out := runHostKeyPersistence(t, etc, sysdir)

	live := hostKeyFiles(t, etc)
	for _, name := range []string{
		"ssh_host_rsa_key", "ssh_host_rsa_key.pub",
		"ssh_host_ecdsa_key", "ssh_host_ecdsa_key.pub",
		"ssh_host_ed25519_key", "ssh_host_ed25519_key.pub",
	} {
		if live[name] == "" {
			t.Errorf("no %s was generated:\n%s", name, out)
		}
	}

	if !strings.HasSuffix(strings.TrimSpace(live["ssh_host_ed25519_key.pub"]), " "+HostKeyComment) {
		t.Errorf("the generated key does not carry %q: %q", HostKeyComment, live["ssh_host_ed25519_key.pub"])
	}

	stored := hostKeyFiles(t, filepath.Join(sysdir, "ssh"))
	for name, content := range live {
		if stored[name] != content {
			t.Errorf("%s on the data disk is not the generated key", name)
		}
	}

	// The next boot restores what the first one saved and makes nothing new.
	again := t.TempDir()
	runHostKeyPersistence(t, again, sysdir)

	if got := hostKeyFiles(t, again); got["ssh_host_ed25519_key.pub"] != live["ssh_host_ed25519_key.pub"] {
		t.Error("a later boot did not restore the keys the first boot saved")
	}
}

// A recycled bastion boots a fresh clone whose /etc/ssh holds no keys, or
// an older template's shared keys, and its data disk holds its own. The
// restore wins in both cases, and nothing is generated.
func TestDatasetScriptRestoresARecycledBastionsOwnKeys(t *testing.T) {
	t.Parallel()

	own, sysdir := t.TempDir(), t.TempDir()
	runHostKeyPersistence(t, own, sysdir)
	want := hostKeyFiles(t, own)

	for name, prepare := range map[string]func(t *testing.T, etc string){
		"empty clone": func(*testing.T, string) {},
		"older template's keys": func(t *testing.T, etc string) {
			t.Helper()

			for _, file := range []string{"ssh_host_ed25519_key", "ssh_host_ed25519_key.pub"} {
				if err := os.WriteFile(filepath.Join(etc, file), []byte("template\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			etc := t.TempDir()
			prepare(t, etc)

			out := runHostKeyPersistence(t, etc, sysdir)

			got := hostKeyFiles(t, etc)
			for file, content := range want {
				if got[file] != content {
					t.Errorf("%s is not the bastion's own key:\n%s", file, out)
				}
			}

			if strings.Contains(out, "generated") {
				t.Errorf("a recycled bastion generated keys:\n%s", out)
			}
		})
	}
}
