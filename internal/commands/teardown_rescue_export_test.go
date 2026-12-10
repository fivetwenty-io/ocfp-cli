//go:build !windows

package commands

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	bastionssh "github.com/fivetwenty-io/ocfp-cli/internal/bastion/ssh"
)

// rexpBloc is the bloc every rescue export test exports.
const rexpBloc = "lab-one"

// rexpSecret is a value no export output may ever show.
const rexpSecret = "s3cr3t-admin-password-value"

// rexpNow is the time each test's export runs at.
var rexpNow = time.Date(2026, 12, 10, 15, 4, 5, 0, time.UTC) //nolint:gochecknoglobals // a fixed test time

// rexpHost is a fake bastion: a home and a state home on local disk, which
// a localRescueRunner reaches with bash instead of ssh.
type rexpHost struct {
	home, state string
}

func newRexpHost(t *testing.T) rexpHost {
	t.Helper()

	base := t.TempDir()

	return rexpHost{home: filepath.Join(base, "home"), state: filepath.Join(base, "xdg-state")}
}

// rescueDir is where teardown.rescue writes the rescue on the fake bastion.
func (h rexpHost) rescueDir() string {
	return filepath.Join(h.home, "ocfp", "rescue", rexpBloc, "20261209T120000Z")
}

// markerPath is the rescue marker on the fake bastion.
func (h rexpHost) markerPath() string {
	return filepath.Join(h.state, "ocfp", "teardown", rexpBloc, "rescue-verified")
}

// writeRescue writes files into the rescue directory and a marker that
// records each one's size and digest, as teardown.rescue does.
func (h rexpHost) writeRescue(t *testing.T, files map[string]string) {
	t.Helper()

	dir := h.rescueDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	type entry struct {
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}

	marker := struct {
		Dir     string  `json:"dir"`
		Record  string  `json:"record"`
		Written string  `json:"written"`
		Files   []entry `json:"files"`
	}{Dir: dir, Record: "secret/exodus/lab-one-mgmt/bosh/deployments/1", Written: "20261209T120001Z"}

	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}

	slices.Sort(names)

	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(files[n]), 0o600); err != nil {
			t.Fatal(err)
		}

		sum := sha256.Sum256([]byte(files[n]))
		marker.Files = append(marker.Files, entry{Name: n, Size: int64(len(files[n])), SHA256: hex.EncodeToString(sum[:])})
	}

	h.writeMarker(t, marker)
}

func (h rexpHost) writeMarker(t *testing.T, marker any) {
	t.Helper()

	b, err := json.Marshal(marker)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(h.markerPath()), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(h.markerPath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// rexpFiles is a rescue like the one teardown.rescue writes.
func rexpFiles() map[string]string {
	return map[string]string{
		"lab-one-mgmt-state.json": `{"current_vm_cid":"vm-1","disks":[{"cid":"disk-1"}]}`,
		"lab-one-mgmt.yml":        "name: lab-one-mgmt\n",
		"lab-one-mgmt.vars":       "admin_password: " + rexpSecret + "\n",
		"config-export.json":      `{"secret/config/lab-one":{"token":"` + rexpSecret + `"}}`,
		"exodus-export.json":      `{"secret/exodus/lab-one-mgmt/bosh":{"admin_password":"` + rexpSecret + `"}}`,
	}
}

// localRescueRunner stands in for ssh to the bastion. It runs each script
// with a local bash whose home and state home are the fake bastion's, and
// calls before, when set, with the number of each call before it runs.
type localRescueRunner struct {
	host   rexpHost
	before func(call int)
	noise  string
	calls  int
}

func (r *localRescueRunner) Run(ctx context.Context, script string, stdout io.Writer) error {
	r.calls++
	if r.before != nil {
		r.before(r.calls)
	}

	if r.noise != "" {
		_, _ = io.WriteString(stdout, r.noise)
	}

	// Run the script the way sshd runs the remote command ssh sends: the
	// words `ocfp ssh` wraps it in, joined, under the login user's shell.
	cmd := exec.CommandContext(ctx, "sh", "-c", strings.Join(wrapRemoteCommand([]string{script}), " "))
	cmd.Env = []string{"HOME=" + r.host.home, "XDG_STATE_HOME=" + r.host.state, "PATH=" + os.Getenv("PATH")}
	cmd.Stdout = stdout

	var stderr bytes.Buffer

	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		return errors.New(strings.TrimSpace(stderr.String()) + ": " + err.Error())
	}

	return nil
}

// runRexp exports the fake bastion's rescue into root and returns what it
// printed and its error.
func runRexp(t *testing.T, runner rescueRunner, root string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	x := &rescueExporter{
		bloc:   rexpBloc,
		root:   root,
		runner: runner,
		now:    func() time.Time { return rexpNow },
		out:    &out,
	}

	err := x.export(context.Background())

	return out.String(), err
}

func wantRexpCode(t *testing.T, err error, code string) {
	t.Helper()

	var rerr *rescueExportError
	if !errors.As(err, &rerr) {
		t.Fatalf("want a %s refusal, got %v", code, err)
	}

	if rerr.Code != code {
		t.Fatalf("want code %s, got %s (%v)", code, rerr.Code, err)
	}
}

// noSecrets fails when out shows a file's contents or a digest.
func noSecrets(t *testing.T, out string, files map[string]string) {
	t.Helper()

	if strings.Contains(out, rexpSecret) {
		t.Fatalf("output shows a secret value:\n%s", out)
	}

	for _, body := range files {
		sum := sha256.Sum256([]byte(body))
		if strings.Contains(out, hex.EncodeToString(sum[:])) {
			t.Fatalf("output shows a digest:\n%s", out)
		}
	}
}

func TestRescueExportCopiesAndVerifiesTheRescue(t *testing.T) {
	host := newRexpHost(t)
	files := rexpFiles()
	host.writeRescue(t, files)

	root := filepath.Join(t.TempDir(), "exports")

	out, err := runRexp(t, &localRescueRunner{host: host}, root)
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	dest := filepath.Join(root, "20261210T150405Z")

	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("export directory: %v", err)
	}

	if info.Mode().Perm() != 0o700 {
		t.Fatalf("export directory mode %o, want 700", info.Mode().Perm())
	}

	for name, body := range files {
		p := filepath.Join(dest, name)

		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		if string(got) != body {
			t.Fatalf("%s differs from the bastion's copy", name)
		}

		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}

		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %o, want 600", name, fi.Mode().Perm())
		}

		if !strings.Contains(out, name) {
			t.Fatalf("output does not name %s:\n%s", name, out)
		}
	}

	if _, err := os.Stat(dest + rescueExportIncompleteSuffix); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a verified export left its incomplete directory: %v", err)
	}

	if !strings.Contains(out, "5 files") || !strings.Contains(out, dest) {
		t.Fatalf("summary lacks the count or the destination:\n%s", out)
	}

	noSecrets(t, out, files)
}

// A bastion's login shell can print a banner before the script runs, and
// the export must read past it.
func TestRescueExportReadsPastLoginNoise(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, rexpFiles())

	root := t.TempDir()

	_, err := runRexp(t, &localRescueRunner{host: host, noise: "Welcome to the bastion\nlast login: today\n"}, root)
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	if _, err := os.Stat(filepath.Join(root, "20261210T150405Z", "lab-one-mgmt.yml")); err != nil {
		t.Fatalf("export: %v", err)
	}
}

func TestRescueExportRefusesWithoutAMarker(t *testing.T) {
	host := newRexpHost(t)
	root := filepath.Join(t.TempDir(), "exports")

	_, err := runRexp(t, &localRescueRunner{host: host}, root)
	wantRexpCode(t, err, codeRescueExportMissing)

	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused export created %s: %v", root, err)
	}
}

func TestRescueExportRefusesAMissingRescueDirectory(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, rexpFiles())

	if err := os.RemoveAll(host.rescueDir()); err != nil {
		t.Fatal(err)
	}

	_, err := runRexp(t, &localRescueRunner{host: host}, t.TempDir())
	wantRexpCode(t, err, codeRescueExportMissing)
}

func TestRescueExportRefusesAnEmptyRescueDirectory(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, map[string]string{})

	_, err := runRexp(t, &localRescueRunner{host: host}, t.TempDir())
	wantRexpCode(t, err, codeRescueExportEmpty)
}

func TestRescueExportRefusesAMarkerThatDoesNotParse(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, rexpFiles())
	host.writeMarker(t, "not a marker")

	_, err := runRexp(t, &localRescueRunner{host: host}, t.TempDir())
	wantRexpCode(t, err, codeRescueExportInvalid)
}

// A marker naming a directory outside the bloc's rescue is refused before
// anything reaches the bastion's shell with that path.
func TestRescueExportRefusesAMarkerOutsideTheBlocRescue(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, rexpFiles())
	host.writeMarker(t, map[string]any{"dir": "/etc/ssh", "files": []any{}})

	runner := &localRescueRunner{host: host}

	_, err := runRexp(t, runner, t.TempDir())
	wantRexpCode(t, err, codeRescueExportInvalid)

	if runner.calls != 1 {
		t.Fatalf("the bastion was reached %d times, want only the marker read", runner.calls)
	}
}

// The rescue on the bastion must still be the one the marker verified.
func TestRescueExportRefusesARescueThatNoLongerMatchesItsMarker(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, rexpFiles())

	if err := os.WriteFile(filepath.Join(host.rescueDir(), "lab-one-mgmt.yml"), []byte("name: changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := filepath.Join(t.TempDir(), "exports")

	out, err := runRexp(t, &localRescueRunner{host: host}, root)
	wantRexpCode(t, err, codeRescueExportMismatch)

	if !strings.Contains(err.Error(), "lab-one-mgmt.yml") {
		t.Fatalf("the refusal does not name the file: %v", err)
	}

	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused export created %s: %v", root, err)
	}

	noSecrets(t, out+err.Error(), rexpFiles())
}

func TestRescueExportRefusesAnExistingExport(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, rexpFiles())

	root := t.TempDir()
	dest := filepath.Join(root, "20261210T150405Z")

	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}

	keep := filepath.Join(dest, "lab-one-mgmt.yml")
	if err := os.WriteFile(keep, []byte("an earlier export\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := runRexp(t, &localRescueRunner{host: host}, root)
	wantRexpCode(t, err, codeRescueExportExists)

	got, err := os.ReadFile(keep)
	if err != nil || string(got) != "an earlier export\n" {
		t.Fatalf("an earlier export changed: %q, %v", got, err)
	}
}

func TestRescueExportRefusesALeftIncompleteExport(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, rexpFiles())

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "20261210T150405Z"+rescueExportIncompleteSuffix), 0o700); err != nil {
		t.Fatal(err)
	}

	_, err := runRexp(t, &localRescueRunner{host: host}, root)
	wantRexpCode(t, err, codeRescueExportExists)
}

// A file that changes between the bastion's digests and the copy leaves the
// copy marked incomplete.
func TestRescueExportMarksACopyThatDoesNotMatchIncomplete(t *testing.T) {
	host := newRexpHost(t)
	files := rexpFiles()
	host.writeRescue(t, files)

	runner := &localRescueRunner{host: host, before: func(call int) {
		if call == 3 {
			_ = os.WriteFile(filepath.Join(host.rescueDir(), "lab-one-mgmt.vars"), []byte("admin_password: other\n"), 0o600)
		}
	}}

	root := t.TempDir()

	out, err := runRexp(t, runner, root)
	wantRexpCode(t, err, codeRescueExportMismatch)

	if !strings.Contains(err.Error(), "lab-one-mgmt.vars") {
		t.Fatalf("the refusal does not name the file: %v", err)
	}

	dest := filepath.Join(root, "20261210T150405Z")
	if _, err := os.Stat(dest); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an unverified copy took the export's name: %v", err)
	}

	if _, err := os.Stat(dest + rescueExportIncompleteSuffix); err != nil {
		t.Fatalf("the partial copy is not left marked incomplete: %v", err)
	}

	if !strings.Contains(err.Error(), dest+rescueExportIncompleteSuffix) {
		t.Fatalf("the refusal does not name the incomplete copy: %v", err)
	}

	noSecrets(t, out+err.Error(), files)
}

func TestRescueExportMarksACopyMissingAFileIncomplete(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, rexpFiles())

	runner := &localRescueRunner{host: host, before: func(call int) {
		if call == 3 {
			_ = os.Remove(filepath.Join(host.rescueDir(), "config-export.json"))
		}
	}}

	root := t.TempDir()

	_, err := runRexp(t, runner, root)
	wantRexpCode(t, err, codeRescueExportMismatch)

	if !strings.Contains(err.Error(), "config-export.json") {
		t.Fatalf("the refusal does not name the missing file: %v", err)
	}

	if _, err := os.Stat(filepath.Join(root, "20261210T150405Z"+rescueExportIncompleteSuffix)); err != nil {
		t.Fatalf("the partial copy is not left marked incomplete: %v", err)
	}
}

func TestRescueExportRefusesARescueHoldingASymlink(t *testing.T) {
	host := newRexpHost(t)
	host.writeRescue(t, rexpFiles())

	if err := os.Symlink("/etc/passwd", filepath.Join(host.rescueDir(), "link")); err != nil {
		t.Fatal(err)
	}

	_, err := runRexp(t, &localRescueRunner{host: host}, t.TempDir())
	wantRexpCode(t, err, codeRescueExportInvalid)
}

// A failure to reach the bastion is coded, and creates nothing.
func TestRescueExportReportsATransportFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "exports")

	_, err := runRexp(t, failingRescueRunner{}, root)
	wantRexpCode(t, err, codeRescueExportFailed)

	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a failed export created %s: %v", root, err)
	}
}

type failingRescueRunner struct{}

func (failingRescueRunner) Run(context.Context, string, io.Writer) error {
	return errors.New("ssh: connect to host 10.0.0.5 port 22: Connection refused")
}

// The live runner reaches the bastion with the argv `ocfp ssh bastion`
// builds, so the bastion's host key is checked the same way.
func TestSSHRescueRunnerUsesTheBastionSSHCommand(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")

	var got []string

	r := &sshRescueRunner{
		route:   sshRoute{Host: "10.0.0.5", HostIsBastion: true},
		user:    "ubuntu",
		keyPath: "/keys/id_ed25519",
		stderr:  io.Discard,
		run: func(cmd *exec.Cmd, _ io.Writer, bastionHost string) error {
			got = cmd.Args

			if bastionHost != "10.0.0.5" {
				t.Fatalf("host key failures are read for %q, want the bastion", bastionHost)
			}

			if cmd.Stdin != nil {
				t.Fatal("the copy's ssh reads the operator's stdin")
			}

			_, err := io.WriteString(cmd.Stdout, "ok")

			return err
		},
	}

	var out bytes.Buffer
	if err := r.Run(context.Background(), "printf ok", &out); err != nil {
		t.Fatal(err)
	}

	want, err := buildBastionSSHCommand("10.0.0.5", "ubuntu", "/keys/id_ed25519", "", nil, []string{"printf ok"})
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(got, want) {
		t.Fatalf("argv\n got %q\nwant %q", got, want)
	}

	hostKey, err := bastionssh.BastionHostKeyOptions()
	if err != nil {
		t.Fatal(err)
	}

	for _, opt := range hostKey {
		if !slices.Contains(got, opt) {
			t.Fatalf("argv lacks the bastion host key option %q: %q", opt, got)
		}
	}

	if out.String() != "ok" {
		t.Fatalf("stdout %q", out.String())
	}
}

func TestTeardownHasTheRescueExportCommand(t *testing.T) {
	cmd, _, err := NewTeardownCmd().Find([]string{"rescue-export"})
	if err != nil || cmd.Name() != "rescue-export" {
		t.Fatalf("teardown rescue-export not found: %v", err)
	}

	if cmd.Flags().Lookup("to") == nil {
		t.Fatal("rescue-export has no --to flag")
	}

	if cmd.Short == "" || !strings.Contains(cmd.Long, "rescue-verified") {
		t.Fatal("rescue-export lacks its help text")
	}
}

// The copy takes only plain files and directories with plain names, even
// when the stream holds something the bastion's listing did not show.
func TestExtractRescueRefusesUnsafeEntries(t *testing.T) {
	cases := map[string]tar.Header{
		"a parent escape":   {Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o600},
		"an absolute name":  {Name: "/tmp/evil", Typeflag: tar.TypeReg, Mode: 0o600},
		"a symlink":         {Name: "./link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd", Mode: 0o777},
		"a hard link":       {Name: "./hard", Typeflag: tar.TypeLink, Linkname: "./a", Mode: 0o600},
		"an oversized file": {Name: "./big", Typeflag: tar.TypeReg, Size: rescueExportFileMax + 1, Mode: 0o600},
	}

	for name, hdr := range cases {
		t.Run(name, func(t *testing.T) {
			var stream bytes.Buffer

			stream.WriteString(rescueExportSentinel + "\n")

			tw := tar.NewWriter(&stream)

			if err := tw.WriteHeader(&hdr); err != nil {
				t.Fatal(err)
			}

			// The oversized file is refused from its header, so its body is
			// never written, and Close reports that.
			_ = tw.Close()

			dir := t.TempDir()

			err := extractRescue(&stream, dir)
			wantRexpCode(t, err, codeRescueExportInvalid)

			entries, _ := os.ReadDir(dir)
			if len(entries) != 0 {
				t.Fatalf("an unsafe entry wrote %d entries", len(entries))
			}
		})
	}
}
