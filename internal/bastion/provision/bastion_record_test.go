package provision

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// fakeSafe stands in for safe on the bastion. It lists the targets named in
// FAKE_SAFE_TARGETS, keeps each path:key=value line in a store file, and
// logs every target it was pinned to and every write it made.
const fakeSafe = `#!/bin/bash
set -euo pipefail
dir="$FAKE_SAFE_DIR"
store="$dir/store"
touch "$store"
if [ "$1" = "targets" ]; then
    for name in $FAKE_SAFE_TARGETS; do printf '{"name": "%s"}\n' "$name"; done
    exit 0
fi
[ "$1" = "-T" ] || { echo "safe ran without -T" >&2; exit 2; }
echo "$2" >> "$dir/targets-used"
shift 2
cmd="$1"; shift
case "$cmd" in
exists) cut -d= -f1 "$store" | grep -qxF -- "$1" ;;
get) grep -F -- "$1=" "$store" | head -n 1 | cut -d= -f2- ;;
set)
    key="${2%%=*}"
    grep -vF -- "$1:$key=" "$store" > "$store.tmp" || true
    mv "$store.tmp" "$store"
    echo "$1:$2" >> "$store"
    echo "$1" >> "$dir/writes"
    ;;
*) echo "unexpected safe command $cmd" >&2; exit 2 ;;
esac
`

func testFingerprint(t *testing.T, seed byte) string {
	t.Helper()

	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))

	pub, err := gossh.NewPublicKey(priv.Public())
	require.NoError(t, err)

	return gossh.FingerprintSHA256(pub)
}

type recordRun struct {
	out     string
	err     error
	store   string
	writes  int
	targets string
}

// runRecordScript runs the record script with the fake safe and the given
// targets registered, against a store that starts with the given lines.
func runRecordScript(t *testing.T, script, targets, store string) recordRun {
	t.Helper()

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "safe"), []byte(fakeSafe), 0o700)) // #nosec G306 -- the fake must run
	require.NoError(t, os.WriteFile(filepath.Join(dir, "store"), []byte(store), 0o600))

	stubs := "#!/bin/bash\nset -euo pipefail\nlog_info() { echo \"$1\"; }\nlog_success() { echo \"$1\"; }\n" +
		"log_warning() { echo \"$1\"; }\nlog_error() { echo \"$1\" >&2; }\nexport OCFP_BLOC=lab\n"

	path := filepath.Join(dir, "record.sh")
	require.NoError(t, os.WriteFile(path, []byte(stubs+script+"\n"), 0o600))

	cmd := exec.CommandContext(t.Context(), "bash", path)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_SAFE_DIR="+dir,
		"FAKE_SAFE_TARGETS="+targets,
		// No bloc's vault migration is recorded in a fresh state directory.
		"OCFP_HOME=",
		"XDG_STATE_HOME="+filepath.Join(dir, "state"))

	out, err := cmd.CombinedOutput()

	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- a file in the test's own temp dir

		return string(data)
	}

	return recordRun{
		out:     string(out),
		err:     err,
		store:   read("store"),
		writes:  strings.Count(read("writes"), "\n"),
		targets: read("targets-used"),
	}
}

func TestBastionHostKeyRecordScriptRefusesABadFingerprint(t *testing.T) {
	t.Parallel()

	for _, bad := range []string{"", "SHA256:x'; rm -rf / #", "MD5:aa"} {
		_, err := BastionHostKeyRecordScript(bad)
		assert.Equal(t, vault.CodeBastionHostKeyFingerprintInvalid, firstrun.CodeOf(err), "%q", bad)
	}
}

func TestBastionHostKeyRecordScriptWritesOnceToTheBlocTarget(t *testing.T) {
	t.Parallel()

	fp := testFingerprint(t, 1)
	script, err := BastionHostKeyRecordScript(fp)
	require.NoError(t, err)

	leaf := "secret/config/lab/mgmt/bastion:host_key_fingerprint"

	first := runRecordScript(t, script, "lab-inception lab2-mgmt", "")
	require.NoError(t, first.err, first.out)
	assert.Equal(t, 1, first.writes)
	assert.Contains(t, first.store, leaf+"="+fp+"\n")
	assert.Contains(t, first.out, "recorded")
	assert.NotContains(t, first.targets, "lab2-mgmt", "a sibling bloc's target was used")

	rerun := runRecordScript(t, script, "lab-inception", first.store)
	require.NoError(t, rerun.err, rerun.out)
	assert.Zero(t, rerun.writes, "a rerun with the same key wrote the leaf again")
	assert.Contains(t, rerun.out, "already holds")
}

func TestBastionHostKeyRecordScriptReplacesAChangedKey(t *testing.T) {
	t.Parallel()

	fp := testFingerprint(t, 2)
	script, err := BastionHostKeyRecordScript(fp)
	require.NoError(t, err)

	old := "secret/config/lab/mgmt/bastion:host_key_fingerprint=" + testFingerprint(t, 3) + "\n" +
		"secret/config/lab/mgmt/bastion:other=kept\n"

	run := runRecordScript(t, script, "lab-mgmt lab-inception", old)
	require.NoError(t, run.err, run.out)
	assert.Equal(t, 1, run.writes)
	assert.Contains(t, run.store, "secret/config/lab/mgmt/bastion:host_key_fingerprint="+fp+"\n")
	assert.Contains(t, run.store, "secret/config/lab/mgmt/bastion:other=kept\n")
	assert.NotContains(t, run.store, testFingerprint(t, 3))
	assert.Contains(t, run.out, "replaced")
	assert.NotContains(t, run.targets, "lab-mgmt", "an unmigrated bloc's inception target must win")
}

func TestBastionHostKeyRecordScriptRefusesWithoutABlocTarget(t *testing.T) {
	t.Parallel()

	script, err := BastionHostKeyRecordScript(testFingerprint(t, 4))
	require.NoError(t, err)

	run := runRecordScript(t, script, "lab2-mgmt lab2-inception", "")
	require.Error(t, run.err, run.out)
	assert.Zero(t, run.writes)
	assert.Contains(t, run.out, "no safe target is registered for bloc lab")
}

func TestBastionHostKeyRecordScriptPassesShellcheck(t *testing.T) {
	t.Parallel()

	shellcheck, err := exec.LookPath("shellcheck")
	if err != nil {
		t.Skip("shellcheck is not available")
	}

	script, err := BastionHostKeyRecordScript(testFingerprint(t, 5))
	require.NoError(t, err)

	stubs := "#!/bin/bash\nset -euo pipefail\nlog_info() { :; }\nlog_success() { :; }\n" +
		"log_warning() { :; }\nlog_error() { :; }\nexport OCFP_BLOC=lab\n"

	path := filepath.Join(t.TempDir(), "script.sh")
	require.NoError(t, os.WriteFile(path, []byte(stubs+script+"\n"), 0o600))

	out, err := exec.CommandContext(t.Context(), shellcheck, "-s", "bash", "-S", "warning", "-f", "gcc", path).CombinedOutput()
	assert.NoError(t, err, "%s", out)
}

func TestBastionHostKeyRecordScriptNamesOnlyTheOneLeaf(t *testing.T) {
	t.Parallel()

	fp := testFingerprint(t, 6)
	script, err := BastionHostKeyRecordScript(fp)
	require.NoError(t, err)

	assert.Equal(t, 1, strings.Count(script, "secret/"), "the script names another vault path")
	assert.Contains(t, script, `"secret/config/${OCFP_BLOC}/mgmt/bastion"`)
	assert.Equal(t, 1, strings.Count(script, fp), "the fingerprint appears more than once")
	assert.Equal(t, 1, strings.Count(script, "ocfp_bloc_safe set "), "the script writes more than once")
	assert.Contains(t, script, `"host_key_fingerprint=${BASTION_HOST_KEY_FINGERPRINT}" >/dev/null`)

	for _, word := range []string{"token", "password", "secret_id", "code", "export", "echo \"$BASTION"} {
		assert.NotContains(t, strings.ToLower(script), word, "the script mentions %q", word)
	}
}
