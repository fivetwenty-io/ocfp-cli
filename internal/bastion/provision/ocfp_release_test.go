package provision

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
)

func testDigest(seed string) string {
	sum := sha256.Sum256([]byte(seed))

	return hex.EncodeToString(sum[:])
}

func testRelease() OCFPRelease {
	return OCFPRelease{
		Version: "0.1.0",
		Digests: map[string]string{"amd64": testDigest("amd64"), "arm64": testDigest("arm64")},
	}
}

func mustScript(t *testing.T, rel OCFPRelease, force bool) string {
	t.Helper()

	script, err := GenerateOCFPReleaseInstallScript(rel, force)
	if err != nil {
		t.Fatalf("GenerateOCFPReleaseInstallScript: %v", err)
	}

	return script
}

func TestGenerateOCFPReleaseInstallScript_PinnedVersion(t *testing.T) {
	t.Parallel()

	script := mustScript(t, testRelease(), false)

	for _, want := range []string{
		`OCFP_VERSION='0.1.0'`,
		"https://github.com/fivetwenty-io/ocfp-cli/releases/download/v${OCFP_VERSION}/${OCFP_ASSET}",
		"ocfp_${OCFP_VERSION}_linux_${OCFP_ARCH}.tar.gz",
		"/usr/local/bin/ocfp",
		`x86_64) OCFP_ARCH="amd64"; OCFP_SHA256='` + testDigest("amd64") + `'`,
		`aarch64|arm64) OCFP_ARCH="arm64"; OCFP_SHA256='` + testDigest("arm64") + `'`,
		`trap 'rm -rf "${OCFP_DL}"; if [ -n "${OCFP_ROOT_DIR}" ]; then sudo rm -rf "${OCFP_ROOT_DIR}"; fi' EXIT`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script is missing %q\n%s", want, script)
		}
	}
}

// TestGenerateOCFPReleaseInstallScript_NeverTrustsItsOwnSums pins the
// rule that the bastion checks the tarball against the digest the
// workstation verified, and never against a SHA256SUMS file or a latest
// lookup of its own.
func TestGenerateOCFPReleaseInstallScript_NeverTrustsItsOwnSums(t *testing.T) {
	t.Parallel()

	for _, force := range []bool{false, true} {
		script := mustScript(t, testRelease(), force)

		for _, banned := range []string{"SHA256SUMS\"", "_SHA256SUMS", "api.github.com", "releases/latest", "GITHUB_TOKEN", "jq "} {
			if strings.Contains(script, banned) {
				t.Errorf("force=%v: the script holds %q\n%s", force, banned, script)
			}
		}
	}
}

// TestGenerateOCFPReleaseInstallScript_ChecksInARootOwnedDirectory pins
// the order of the root steps. The check reads the copy in the root-owned
// directory, and extraction and install read only from there.
func TestGenerateOCFPReleaseInstallScript_ChecksInARootOwnedDirectory(t *testing.T) {
	t.Parallel()

	script := mustScript(t, testRelease(), false)

	order := []string{
		`OCFP_ROOT_DIR="$(sudo mktemp -d)"`,
		`sudo chmod 0700 "${OCFP_ROOT_DIR}"`,
		`sudo install -m 0600 -o root -g root "${OCFP_DL}/${OCFP_ASSET}" "${OCFP_ROOT_DIR}/ocfp.tar.gz"`,
		`"${OCFP_ROOT_DIR}/ocfp.tar.gz" | sudo sha256sum -c --quiet --strict -`,
		`sudo tar --no-same-owner --no-same-permissions -C "${OCFP_ROOT_DIR}/extract" -xzf "${OCFP_ROOT_DIR}/ocfp.tar.gz" ocfp`,
		`sudo test -L "${OCFP_ROOT_DIR}/extract/ocfp"`,
		`sudo install -m 0755 -o root -g root "${OCFP_ROOT_DIR}/extract/ocfp" "${OCFP_INSTALL_PATH}"`,
	}

	at := 0

	for _, step := range order {
		i := strings.Index(script[at:], step)
		if i < 0 {
			t.Fatalf("the script lacks %q after offset %d\n%s", step, at, script)
		}

		at += i + len(step)
	}

	if strings.Contains(script, `-xzf "${OCFP_DL}`) || strings.Contains(script, `"${OCFP_DL}/extract`) {
		t.Errorf("the script extracts from the operator's download directory\n%s", script)
	}
}

func TestGenerateOCFPReleaseInstallScript_SkipsWhenInstalledVersionMatches(t *testing.T) {
	t.Parallel()

	script := mustScript(t, testRelease(), false)

	if !strings.Contains(script, `"OCFP CLI v${OCFP_VERSION} "`) {
		t.Errorf("script should compare the installed `ocfp version` banner before downloading\n%s", script)
	}
}

func TestGenerateOCFPReleaseInstallScript_ForceSkipsTheVersionGuard(t *testing.T) {
	t.Parallel()

	script := mustScript(t, testRelease(), true)

	if strings.Contains(script, `"OCFP CLI v${OCFP_VERSION} "`) {
		t.Errorf("force must reinstall even when the banner matches\n%s", script)
	}

	if !strings.Contains(script, "Forcing reinstall") {
		t.Errorf("force should say so in the log\n%s", script)
	}
}

func TestGenerateOCFPReleaseInstallScript_RejectsUnknownArch(t *testing.T) {
	t.Parallel()

	script := mustScript(t, testRelease(), false)

	if !strings.Contains(script, "unsupported architecture") {
		t.Errorf("script should fail loudly on an architecture without a release asset\n%s", script)
	}
}

func TestGenerateOCFPReleaseInstallScript_FailsAnArchWithNoVerifiedTarball(t *testing.T) {
	t.Parallel()

	rel := testRelease()
	delete(rel.Digests, "arm64")

	script := mustScript(t, rel, false)

	if !strings.Contains(script, `aarch64|arm64) log_error "the verified ocfp release ${OCFP_VERSION} has no linux arm64 tarball"; exit 1 ;;`) {
		t.Errorf("an arch with no verified digest must fail before any download\n%s", script)
	}
}

func TestGenerateOCFPReleaseInstallScript_RefusesAnUnsafeRelease(t *testing.T) {
	t.Parallel()

	cases := map[string]OCFPRelease{
		"no version":       {Digests: testRelease().Digests},
		"a shell version":  {Version: "0.1.0'; rm -rf /; '", Digests: testRelease().Digests},
		"a v prefix":       {Version: "v0.1.0", Digests: testRelease().Digests},
		"no digests":       {Version: "0.1.0"},
		"an unknown arch":  {Version: "0.1.0", Digests: map[string]string{"riscv64": testDigest("x")}},
		"a short digest":   {Version: "0.1.0", Digests: map[string]string{"amd64": testDigest("x")[:63]}},
		"an upper digest":  {Version: "0.1.0", Digests: map[string]string{"amd64": strings.ToUpper(testDigest("x"))}},
		"a quoted digest":  {Version: "0.1.0", Digests: map[string]string{"amd64": testDigest("x")[:60] + "'; x"}},
		"an empty digest":  {Version: "0.1.0", Digests: map[string]string{"amd64": ""}},
		"a newline digest": {Version: "0.1.0", Digests: map[string]string{"amd64": testDigest("x") + "\n"}},
	}

	for name, rel := range cases {
		script, err := GenerateOCFPReleaseInstallScript(rel, false)
		if !errors.Is(err, ErrOCFPReleaseInvalid) || script != "" {
			t.Errorf("%s: got %v and a %d-byte script, want ErrOCFPReleaseInvalid and none", name, err, len(script))
		}
	}
}

func TestOCFPReleaseFromVerified(t *testing.T) {
	t.Parallel()

	v := releaseverify.Verified{
		Version: "0.1.0",
		Assets: map[string]string{
			releaseverify.LinuxTarball("0.1.0", "amd64"): testDigest("amd64"),
			"ocfp_0.1.0_darwin_arm64.tar.gz":             testDigest("darwin"),
		},
	}

	rel := OCFPReleaseFromVerified(v)
	if rel.Version != "0.1.0" || len(rel.Digests) != 1 || rel.Digests["amd64"] != testDigest("amd64") {
		t.Fatalf("OCFPReleaseFromVerified: %+v", rel)
	}
}

func TestGenerateOCFPCompletionsScript_InstallsAllThreeShells(t *testing.T) {
	t.Parallel()

	script := GenerateOCFPCompletionsScript()

	for _, want := range []string{
		"completion bash | sudo tee /usr/share/bash-completion/completions/ocfp",
		"completion zsh | sudo tee /usr/share/zsh/site-functions/_ocfp",
		"completion fish | sudo tee /usr/share/fish/vendor_completions.d/ocfp.fish",
		"sudo mkdir -p",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script is missing %q\n%s", want, script)
		}
	}
}

// TestOCFPReleaseScripts_ParseAsBash catches quoting mistakes the substring
// tests cannot. It wraps each fragment in the same strict-mode preamble the
// phase uses and asks bash to parse it.
func TestOCFPReleaseScripts_ParseAsBash(t *testing.T) {
	t.Parallel()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}

	oneArch := testRelease()
	delete(oneArch.Digests, "amd64")

	scripts := map[string]string{
		"pinned":      mustScript(t, testRelease(), false),
		"forced":      mustScript(t, testRelease(), true),
		"one arch":    mustScript(t, oneArch, false),
		"completions": GenerateOCFPCompletionsScript(),
	}

	for name, body := range scripts {
		path := filepath.Join(t.TempDir(), "script.sh")

		content := "#!/bin/bash\nset -euo pipefail\nlog_info() { :; }; log_success() { :; }; log_warning() { :; }; log_error() { :; }\n" + body + "\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("%s: write: %v", name, err)
		}

		out, err := exec.Command(bash, "-n", path).CombinedOutput() // #nosec G204 -- bash from LookPath, path from t.TempDir
		if err != nil {
			t.Errorf("%s: bash -n failed: %v\n%s\n%s", name, err, out, content)
		}
	}
}

// fakeTarball returns a gzipped tar holding an executable ocfp that
// prints the version banner.
func fakeTarball(t *testing.T, version string) []byte {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("#!/bin/sh\necho 'OCFP CLI v" + version + " (test)'\n")

	if err := tw.WriteHeader(&tar.Header{Name: "ocfp", Mode: 0o755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}

	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// runInstall runs the install script against stand-ins for curl, sudo,
// and uname. The curl stand-in serves the tarball from a file and logs
// each URL, sudo drops the owner flags that only root may pass, and
// uname reports x86_64. The install path points into a temporary
// directory.
func runInstall(t *testing.T, rel OCFPRelease, tarball []byte) (string, string, error) {
	t.Helper()

	return runInstallOver(t, rel, tarball, "")
}

// runInstallOver runs the install script the way runInstall does, over an
// ocfp already installed at the install path whose script is installed,
// or over none when installed is empty.
func runInstallOver(t *testing.T, rel OCFPRelease, tarball []byte, installed string) (string, string, error) {
	t.Helper()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}

	for _, tool := range []string{"sha256sum", "tar", "install", "mktemp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}

	dir := t.TempDir()
	tarPath := filepath.Join(dir, "release.tar.gz")
	installPath := filepath.Join(dir, "bin", "ocfp")
	urlLog := filepath.Join(dir, "urls.log")

	if err := os.MkdirAll(filepath.Dir(installPath), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(tarPath, tarball, 0o600); err != nil {
		t.Fatal(err)
	}

	if installed != "" {
		if err := os.WriteFile(installPath, []byte(installed), 0o700); err != nil { // #nosec G306 -- an executable stand-in
			t.Fatal(err)
		}
	}

	script := strings.ReplaceAll(mustScript(t, rel, false), `OCFP_INSTALL_PATH="`+OCFPInstallPath+`"`, `OCFP_INSTALL_PATH="`+installPath+`"`)

	stubs := strings.Join([]string{
		"#!/bin/bash",
		"set -euo pipefail",
		"log_info() { echo \"INFO $*\"; }; log_success() { echo \"OK $*\"; }; log_warning() { echo \"WARN $*\"; }; log_error() { echo \"ERROR $*\" >&2; }",
		"uname() { echo x86_64; }",
		`curl() {`,
		`    local out="" url=""`,
		`    while [ $# -gt 0 ]; do case "$1" in -o) out="$2"; shift 2 ;; -*) shift ;; *) url="$1"; shift ;; esac; done`,
		`    echo "${url}" >> '` + urlLog + `'`,
		`    cp '` + tarPath + `' "${out}"`,
		`}`,
		`sudo() {`,
		`    if [ "$1" = install ]; then`,
		`        shift; local args=()`,
		`        while [ $# -gt 0 ]; do case "$1" in -o|-g) shift 2 ;; *) args+=("$1"); shift ;; esac; done`,
		`        command install "${args[@]}"`,
		`    else "$@"; fi`,
		`}`,
	}, "\n")

	path := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(path, []byte(stubs+"\n"+script+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(bash, path) // #nosec G204 -- bash from LookPath, path from t.TempDir

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	err = cmd.Run()

	urls, _ := os.ReadFile(urlLog) // #nosec G304 -- a path under t.TempDir

	return stdout.String() + stderr.String(), string(urls), err
}

func TestOCFPReleaseInstall_InstallsATarballThatMatchesTheVerifiedDigest(t *testing.T) {
	t.Parallel()

	tarball := fakeTarball(t, "0.1.0")
	sum := sha256.Sum256(tarball)
	rel := OCFPRelease{Version: "0.1.0", Digests: map[string]string{"amd64": hex.EncodeToString(sum[:])}}

	out, urls, err := runInstall(t, rel, tarball)
	if err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}

	if !strings.Contains(out, "OCFP CLI v0.1.0 (test)") {
		t.Errorf("the installed binary did not run\n%s", out)
	}

	want := "https://github.com/fivetwenty-io/ocfp-cli/releases/download/v0.1.0/ocfp_0.1.0_linux_amd64.tar.gz\n"
	if urls != want {
		t.Errorf("downloads %q, want only %q", urls, want)
	}
}

func TestOCFPReleaseInstall_RefusesATarballThatDiffersFromTheVerifiedDigest(t *testing.T) {
	t.Parallel()

	rel := OCFPRelease{Version: "0.1.0", Digests: map[string]string{"amd64": testDigest("not the tarball")}}

	out, _, err := runInstall(t, rel, fakeTarball(t, "0.1.0"))
	if err == nil {
		t.Fatalf("a tarball that differs from the verified digest was installed\n%s", out)
	}

	if !strings.Contains(out, "does not match the SHA-256 the workstation verified") {
		t.Errorf("the refusal does not say why\n%s", out)
	}

	if strings.Contains(out, "Installed ocfp") || strings.Contains(out, "(test)") {
		t.Errorf("the script went on past the refusal\n%s", out)
	}
}

func TestGenerateOCFPReleaseInstallScript_ReadsTheSigningRootsBeforeSkipping(t *testing.T) {
	t.Parallel()

	script := mustScript(t, testRelease(), false)

	for _, want := range []string{`--no-log version --output json`, `"signingRoots": *"shipped"`} {
		if !strings.Contains(script, want) {
			t.Errorf("the version guard should read the installed ocfp's signing roots, missing %q\n%s", want, script)
		}
	}
}

// installedOCFP is an installed ocfp that reports version 0.1.0 and
// answers its JSON version output with jsonOutput, a shell command.
func installedOCFP(jsonOutput string) string {
	return "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  version) echo 'OCFP CLI v0.1.0 (installed)' ;;\n" +
		"  '--no-log version --output json') " + jsonOutput + " ;;\n" +
		"  *) exit 2 ;;\n" +
		"esac\n"
}

// The version guard keeps an installed ocfp of the wanted version only when
// its version output can be read and names the shipped roots, so it fails
// closed on test roots, a missing roots field, and unreadable output.
func TestOCFPReleaseInstall_KeepsOnlyAMatchingShippedOCFP(t *testing.T) {
	t.Parallel()

	tarball := fakeTarball(t, "0.1.0")
	sum := sha256.Sum256(tarball)
	rel := OCFPRelease{Version: "0.1.0", Digests: map[string]string{"amd64": hex.EncodeToString(sum[:])}}

	cases := []struct {
		name      string
		installed string
		reinstall bool
	}{
		{"a matching version with the test roots", installedOCFP(`echo '{"version":"v0.1.0","signingRoots":"test"}'`), true},
		{"a matching version with the test roots, spaced", installedOCFP(`echo '{"version": "v0.1.0", "signingRoots": "test"}'`), true},
		{"a matching version with the shipped roots", installedOCFP(`echo '{"version":"v0.1.0","signingRoots":"shipped"}'`), false},
		{"a matching version with the shipped roots, spaced", installedOCFP(`echo '{"version": "v0.1.0", "signingRoots": "shipped"}'`), false},
		{"a matching version with no roots field", installedOCFP(`echo '{"version":"v0.1.0"}'`), true},
		{"a matching version with output that isn't JSON", installedOCFP(`echo 'not json'`), true},
		{"a matching version whose output can't be read", installedOCFP(`exit 1`), true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			out, urls, err := runInstallOver(t, rel, tarball, tc.installed)
			if err != nil {
				t.Fatalf("install failed: %v\n%s", err, out)
			}

			if got := urls != ""; got != tc.reinstall {
				t.Errorf("reinstalled = %v, want %v\n%s", got, tc.reinstall, out)
			}

			if tc.reinstall && !strings.Contains(out, "OCFP CLI v0.1.0 (test)") {
				t.Errorf("the release did not replace the installed ocfp\n%s", out)
			}

			if !tc.reinstall && !strings.Contains(out, "is already installed") {
				t.Errorf("the installed ocfp was not kept\n%s", out)
			}
		})
	}
}

// TestOCFPReleaseScript_MatchesGoreleaserNaming couples the asset names the
// bastion downloads to the templates goreleaser publishes, so a rename in
// .goreleaser.yaml fails here instead of on every bastion.
func TestOCFPReleaseScript_MatchesGoreleaserNaming(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", ".goreleaser.yaml"))
	if err != nil {
		t.Skipf("goreleaser config not available: %v", err)
	}

	cfg := string(raw)

	for _, want := range []string{
		"{{ .ProjectName }}_{{ .Version }}_{{ .Os }}_{{ .Arch }}",
		"{{ .ProjectName }}_{{ .Version }}_SHA256SUMS",
		"owner: fivetwenty-io",
		"name: ocfp-cli",
		"project_name: ocfp",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf(".goreleaser.yaml no longer contains %q; update ocfp_release.go to match the new naming", want)
		}
	}

	if releaseverify.SumsFile("1.2.3") != "ocfp_1.2.3_SHA256SUMS" || releaseverify.LinuxTarball("1.2.3", "arm64") != "ocfp_1.2.3_linux_arm64.tar.gz" {
		t.Error("releaseverify's asset names no longer match the goreleaser templates")
	}
}
