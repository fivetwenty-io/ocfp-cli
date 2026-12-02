package bastion

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"
)

const registrationBloc = "ocfp-pve-lab-new"

// readRegistrationFile decodes the registration file under dataHome for
// bloc into a map, so a test sees every member the file holds.
func readRegistrationFile(t *testing.T, dataHome, bloc string) map[string]string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(dataHome, bloc, RegistrationFile)) // #nosec G304 -- a test's own temporary file
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]string

	err = json.Unmarshal(data, &got)
	if err != nil {
		t.Fatalf("the registration file is not a JSON object of strings: %v", err)
	}

	return got
}

func TestWriteRegistrationFileHoldsTheBlocAndItsHostKey(t *testing.T) {
	t.Parallel()

	dataHome := t.TempDir()
	fingerprint := gossh.FingerprintSHA256(testEd25519Signer(t, 21).PublicKey())

	path, err := writeRegistrationFile(dataHome, registrationBloc, "pve", fingerprint)
	if err != nil {
		t.Fatal(err)
	}

	if want := filepath.Join(dataHome, registrationBloc, RegistrationFile); path != want {
		t.Fatalf("path = %s, want %s", path, want)
	}

	got := readRegistrationFile(t, dataHome, registrationBloc)
	want := map[string]string{
		"format":         RegistrationFormat,
		"bloc":           registrationBloc,
		"provider":       "pve",
		"bastionHostKey": fingerprint,
	}

	if len(got) != len(want) {
		t.Fatalf("the file holds %d members, want %d", len(got), len(want))
	}

	for k, v := range want {
		if got[k] != v {
			t.Errorf("member %s does not hold the expected value", k)
		}
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if info.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %o, want 600", info.Mode().Perm())
	}

	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}

	if dir.Mode().Perm() != 0o700 {
		t.Errorf("directory mode = %o, want 700", dir.Mode().Perm())
	}
}

func TestWriteRegistrationFileReplacesAnOlderFile(t *testing.T) {
	t.Parallel()

	dataHome := t.TempDir()
	first := gossh.FingerprintSHA256(testEd25519Signer(t, 22).PublicKey())
	second := gossh.FingerprintSHA256(testEd25519Signer(t, 23).PublicKey())

	for _, fp := range []string{first, second} {
		_, err := writeRegistrationFile(dataHome, registrationBloc, "pve", fp)
		if err != nil {
			t.Fatal(err)
		}
	}

	if readRegistrationFile(t, dataHome, registrationBloc)["bastionHostKey"] != second {
		t.Fatal("the file does not hold the newer host key")
	}

	entries, err := os.ReadDir(filepath.Join(dataHome, registrationBloc))
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 1 {
		t.Fatalf("the bloc directory holds %d entries, want only the registration file", len(entries))
	}
}

func TestWriteRegistrationFileRefusesWhatItCannotName(t *testing.T) {
	t.Parallel()

	fingerprint := gossh.FingerprintSHA256(testEd25519Signer(t, 24).PublicKey())

	for name, tc := range map[string]struct {
		dataHome, bloc, fingerprint string
	}{
		"no data directory":   {"", registrationBloc, fingerprint},
		"an invalid bloc":     {t.TempDir(), "lab", fingerprint},
		"a path in the bloc":  {t.TempDir(), "../ocfp-x", fingerprint},
		"a colon-hex key":     {t.TempDir(), registrationBloc, "ab:cd"},
		"a short fingerprint": {t.TempDir(), registrationBloc, "SHA256:short"},
	} {
		_, err := writeRegistrationFile(tc.dataHome, tc.bloc, "pve", tc.fingerprint)
		if err == nil {
			t.Errorf("%s: the write was not refused", name)
		}

		if tc.dataHome != "" {
			entries, _ := os.ReadDir(tc.dataHome)
			if len(entries) != 0 {
				t.Errorf("%s: the refused write left %d entries", name, len(entries))
			}
		}
	}
}

// newRegistrationManager is a host key manager for a valid bloc whose
// data directory is dataHome and whose progress goes to out.
func newRegistrationManager(session SSHClient, dataHome string, dryRun bool, out *bytes.Buffer) *Manager {
	m := newMinimalManager(newBaseConfig(registrationBloc, "pve"))
	m.options = &ProvisioningOptions{DryRun: dryRun, ProgressOut: out}
	m.sshClient = session
	m.enrollment = &enrollmentSources{dataHome: dataHome}

	return m
}

func TestRecordBastionHostKeyWritesTheRegistrationFile(t *testing.T) {
	t.Parallel()

	accepted := testEd25519Signer(t, 25).PublicKey()
	dataHome := t.TempDir()

	var out bytes.Buffer

	err := newRegistrationManager(&hostKeySession{accepted: accepted}, dataHome, false, &out).
		recordBastionHostKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if readRegistrationFile(t, dataHome, registrationBloc)["bastionHostKey"] != gossh.FingerprintSHA256(accepted) {
		t.Fatal("the registration file does not hold the recorded host key")
	}

	progress := out.String()
	if !strings.Contains(progress, filepath.Join(dataHome, registrationBloc, RegistrationFile)) {
		t.Errorf("the progress does not name the registration file: %q", progress)
	}

	if !strings.Contains(progress, "registration form") {
		t.Errorf("the progress does not say the registration form takes the file: %q", progress)
	}
}

func TestRecordBastionHostKeyWritesNoRegistrationFileOnADryRun(t *testing.T) {
	t.Parallel()

	dataHome := t.TempDir()

	var out bytes.Buffer

	err := newRegistrationManager(&hostKeySession{accepted: testEd25519Signer(t, 26).PublicKey()}, dataHome, true, &out).
		recordBastionHostKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	entries, _ := os.ReadDir(dataHome)
	if len(entries) != 0 {
		t.Fatalf("a dry run wrote %d entries", len(entries))
	}
}

func TestRecordBastionHostKeyStandsWhenTheRegistrationFileFails(t *testing.T) {
	t.Parallel()

	// A data directory that is a plain file can hold no bloc directory.
	dataHome := filepath.Join(t.TempDir(), "plain")

	err := os.WriteFile(dataHome, []byte("x"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	session := &hostKeySession{accepted: testEd25519Signer(t, 27).PublicKey()}

	var out bytes.Buffer

	err = newRegistrationManager(session, dataHome, false, &out).recordBastionHostKey(t.Context())
	if err != nil {
		t.Fatalf("a failed registration file failed the phase: %v", err)
	}

	if len(session.scripts()) != 1 {
		t.Fatal("the host key was not recorded in the bloc's config tree")
	}

	if !strings.Contains(out.String(), "was not written") {
		t.Errorf("the progress does not say the registration file was not written: %q", out.String())
	}
}

// TestRegistrationFilesNameNoManagingProduct keeps the managing system's
// product name out of the registration file's code and tests. The name is
// spelled from its code points, so this file doesn't hold it.
func TestRegistrationFilesNameNoManagingProduct(t *testing.T) {
	t.Parallel()

	name := string([]rune{0x63, 0x6f, 0x73, 0x6d, 0x6f, 0x73})

	for _, rel := range []string{"registration_file.go", "registration_file_test.go", "registration_record.go", "registration_record_test.go", "../commands/bastion.go", "../commands/bastion_registration_test.go", "host_key_record.go", "../../docs/init/bastion.md"} {
		data, err := os.ReadFile(rel) // #nosec G304 -- a fixed list of package files
		if err != nil {
			t.Errorf("reading %s: %v", rel, err)

			continue
		}

		if strings.Contains(strings.ToLower(string(data)), name) {
			t.Errorf("%s names the managing system's product", rel)
		}
	}
}
