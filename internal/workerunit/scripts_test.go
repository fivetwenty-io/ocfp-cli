package workerunit_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

const testDir = "/data/bloc-worker/ocfp-lab-drgao"

// testDigest is a sha256 digest as sha256sum prints it.
const testDigest = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

const testHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl root@bastion"

// assertBashScript checks that cmd is one bash -c '...' script that the
// operator's login shell runs whole.
func assertBashScript(t *testing.T, cmd string) {
	t.Helper()

	require.True(t, strings.HasPrefix(cmd, "bash -c '"), cmd)
	require.True(t, strings.HasSuffix(cmd, "'"), cmd)

	body := strings.TrimSuffix(strings.TrimPrefix(cmd, "bash -c '"), "'")
	assert.NotContains(t, body, "'", "the script holds no single quote")
	assert.Contains(t, body, "set -euo pipefail")
}

func TestProbeCommand(t *testing.T) {
	t.Parallel()

	cmd, err := workerunit.ProbeCommand(testBloc)
	require.NoError(t, err)
	assertBashScript(t, cmd)

	for _, want := range []string{
		"id -un", "id -gn", "/etc/ssh/ssh_host_ed25519_key.pub",
		"/usr/local/bin/ocfp --no-log worker enroll prepare --help",
		"/usr/local/bin/ocfp --no-log version --output json",
		"sha256sum /usr/local/bin/ocfp ",
	} {
		assert.Contains(t, cmd, want)
	}

	assert.NotContains(t, cmd, "sudo", "the probe needs no privilege")
	assert.Equal(t, 1, strings.Count(cmd, "sha256sum"), "the probe hashes only the installed ocfp")

	_, err = workerunit.ProbeCommand("bad/bloc")
	require.ErrorIs(t, err, workerunit.ErrInvalidBloc)
}

func TestParseProbe(t *testing.T) {
	t.Parallel()

	out := strings.Join([]string{
		"Welcome to the bastion",
		"user=ubuntu",
		"group=ubuntu",
		"home=/home/ubuntu",
		"enroll_cli=yes",
		"host_key=" + testHostKey,
		"signing_roots=test",
		"ocfp_digest=" + testDigest,
		"",
	}, "\n")

	probe, err := workerunit.ParseProbe(out)
	require.NoError(t, err)

	assert.Equal(t, workerunit.Probe{
		User: "ubuntu", Group: "ubuntu", Home: "/home/ubuntu", HostKey: testHostKey, EnrollCLI: true,
		OCFP: workerunit.OCFPState{SigningRoots: workerunit.SigningRootsTest, Digest: testDigest},
	}, probe)

	probe, err = workerunit.ParseProbe(strings.Replace(out, "enroll_cli=yes", "enroll_cli=no", 1))
	require.NoError(t, err)
	assert.False(t, probe.EnrollCLI)
}

func TestParseProbe_Refusals(t *testing.T) {
	t.Parallel()

	full := map[string]string{
		"user": "ubuntu", "group": "ubuntu", "home": "/home/ubuntu", "enroll_cli": "yes", "host_key": testHostKey,
	}

	render := func(drop string) string {
		var lines []string

		for k, v := range full {
			if k != drop {
				lines = append(lines, k+"="+v)
			}
		}

		return strings.Join(lines, "\n")
	}

	for _, key := range []string{"user", "group", "home"} {
		_, err := workerunit.ParseProbe(render(key))
		require.ErrorIs(t, err, workerunit.ErrProbe, key)
	}

	_, err := workerunit.ParseProbe(render("host_key"))
	require.ErrorIs(t, err, workerunit.ErrNoHostKey)

	_, err = workerunit.ParseProbe(strings.Replace(render(""), "host_key="+testHostKey, "host_key=ssh-rsa AAAAB3Nza", 1))
	require.ErrorIs(t, err, workerunit.ErrNoHostKey)
}

func TestParseOCFPState(t *testing.T) {
	t.Parallel()

	out := strings.Join([]string{
		"Welcome to the bastion",
		"signing_roots=shipped",
		"ocfp_digest=" + strings.Repeat("0", 64),
		"signing_roots=test",
		"ocfp_digest=" + testDigest,
	}, "\n")
	assert.Equal(t, workerunit.OCFPState{SigningRoots: workerunit.SigningRootsTest, Digest: testDigest},
		workerunit.ParseOCFPState(out), "each key's last line wins")

	assert.Equal(t, workerunit.OCFPState{}, workerunit.ParseOCFPState("signing_roots=\nocfp_digest=\n"),
		"a bastion with no ocfp reports nothing")

	assert.Equal(t, workerunit.OCFPState{}, workerunit.ParseOCFPState(
		"signing_roots=someday\nocfp_digest="+strings.ToUpper(testDigest)+"\n"),
		"values that name no known build or digest read as unknown")

	assert.Equal(t, workerunit.OCFPState{}, workerunit.ParseOCFPState(
		"signing_roots=test x\nocfp_digest="+testDigest+"0\n"))
}

// TestOCFPStateCommandReadsTheInstalledOCFP runs the state script against
// a stand-in ocfp at a temporary path, so it reads real version output and
// a real digest.
func TestOCFPStateCommandReadsTheInstalledOCFP(t *testing.T) {
	t.Parallel()

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}

	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum is not installed")
	}

	cmd, err := workerunit.OCFPStateCommand()
	require.NoError(t, err)
	assertBashScript(t, cmd)
	assert.NotContains(t, cmd, "sudo", "the state needs no privilege")

	run := func(t *testing.T, version string) (workerunit.OCFPState, string) {
		t.Helper()

		dir := t.TempDir()
		ocfp := filepath.Join(dir, "ocfp")

		var digest string

		if version != "" {
			script := "#!/bin/sh\n[ \"$1 $2 $3 $4\" = \"--no-log version --output json\" ] || exit 3\necho '" + version + "'\n"
			require.NoError(t, os.WriteFile(ocfp, []byte(script), 0o700)) // #nosec G306 -- an executable stand-in

			sum := sha256.Sum256([]byte(script))
			digest = hex.EncodeToString(sum[:])
		}

		body := strings.TrimSuffix(strings.TrimPrefix(cmd, "bash -c '"), "'")
		body = strings.ReplaceAll(body, workerunit.RemoteOCFP, ocfp)

		out, err := exec.CommandContext(t.Context(), bashPath, "-c", body).CombinedOutput()
		require.NoError(t, err, "%s", out)

		return workerunit.ParseOCFPState(string(out)), digest
	}

	t.Run("a lab build", func(t *testing.T) {
		t.Parallel()

		state, digest := run(t, `{"version":"v0.7.0+testroots","signingRoots":"test","goVersion":"go1.27.4"}`)
		assert.Equal(t, workerunit.OCFPState{SigningRoots: workerunit.SigningRootsTest, Digest: digest}, state)
	})

	t.Run("a release build", func(t *testing.T) {
		t.Parallel()

		state, digest := run(t, `{"version":"v0.7.0","signingRoots": "shipped"}`)
		assert.Equal(t, workerunit.OCFPState{SigningRoots: workerunit.SigningRootsShipped, Digest: digest}, state)
	})

	t.Run("an ocfp that predates the field", func(t *testing.T) {
		t.Parallel()

		state, digest := run(t, `{"version":"v0.6.0"}`)
		assert.Equal(t, workerunit.OCFPState{Digest: digest}, state)
	})

	t.Run("no ocfp", func(t *testing.T) {
		t.Parallel()

		state, _ := run(t, "")
		assert.Equal(t, workerunit.OCFPState{}, state)
	})
}

func TestHostKeyFingerprint(t *testing.T) {
	t.Parallel()

	fp, err := workerunit.HostKeyFingerprint(testHostKey)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(fp, "SHA256:"), fp)
	assert.Len(t, fp, len("SHA256:")+43)

	_, err = workerunit.HostKeyFingerprint("ssh-ed25519 not-base64")
	require.ErrorIs(t, err, workerunit.ErrNoHostKey)
}

func TestDirectoryCommand(t *testing.T) {
	t.Parallel()

	cmd, err := workerunit.DirectoryCommand(testBloc, workerunit.Probe{User: "ubuntu", Group: "ops"})
	require.NoError(t, err)
	assertBashScript(t, cmd)

	assert.Contains(t, cmd, "sudo install -d -m 0755 -o root -g root /data/bloc-worker")
	assert.Contains(t, cmd, "sudo install -d -m 0700 -o ubuntu -g ops "+testDir+" "+testDir+"/ssh "+testDir+"/spool")
	assert.Contains(t, cmd, "sudo install -d -m 0750 -o ubuntu -g ops "+ownerrecord.DefaultDir,
		"the worker writes the owner record as the operator, so the operator owns its directory")

	for name, probe := range map[string]workerunit.Probe{
		"root":      {User: "root", Group: "root"},
		"odd group": {User: "ubuntu", Group: "a b"},
	} {
		_, err := workerunit.DirectoryCommand(testBloc, probe)
		require.ErrorIs(t, err, workerunit.ErrInvalidUnitParams, name)
	}
}

func TestEnrollCommand_WithAnAddress(t *testing.T) {
	t.Parallel()

	cmd, err := workerunit.EnrollCommand(testBloc, true)
	require.NoError(t, err)
	assertBashScript(t, cmd)

	upload, err := workerunit.EnrollmentUploadPath(testBloc)
	require.NoError(t, err)
	assert.Equal(t, testDir+"/.enrollment.upload", upload)

	etc := "sudo install -d -m 0755 -o root -g root /etc/bloc-worker"
	bloc := "printf \"%s\\n\" " + testBloc + " | sudo tee \"$tmp\" >/dev/null"
	address := "sudo cp -- " + upload + " \"$tmp\""
	placed := "sudo mv -f \"$tmp\" /etc/bloc-worker/enrollment"
	prepare := "sudo /usr/local/bin/ocfp --no-log worker enroll prepare --start --json"

	for _, want := range []string{
		etc, bloc, address, placed, prepare,
		"sudo mv -f \"$tmp\" /etc/bloc-worker/bloc",
		"sudo chmod 0644 \"$tmp\"",
		"rm -f -- " + upload,
		workerunit.ChangeMarker + " bloc",
		workerunit.ChangeMarker + " enrollment",
	} {
		assert.Contains(t, cmd, want)
	}

	assert.Less(t, strings.Index(cmd, etc), strings.Index(cmd, bloc))
	assert.Less(t, strings.Index(cmd, placed), strings.Index(cmd, prepare), "the address is in place before prepare reads it")
	assert.True(t, strings.HasSuffix(cmd, prepare+"'"), "prepare's JSON is the last thing the script prints")
}

func TestEnrollCommand_WithNoAddress(t *testing.T) {
	t.Parallel()

	cmd, err := workerunit.EnrollCommand(testBloc, false)
	require.NoError(t, err)
	assertBashScript(t, cmd)

	assert.NotContains(t, cmd, ".enrollment.upload")
	assert.NotContains(t, cmd, "/etc/bloc-worker/enrollment", "with no address the bastion's own address is left alone")
	assert.Contains(t, cmd, "/etc/bloc-worker/bloc")
	assert.Contains(t, cmd, "sudo /usr/local/bin/ocfp --no-log worker enroll prepare --start --json")

	_, err = workerunit.EnrollCommand("bad/bloc", true)
	require.ErrorIs(t, err, workerunit.ErrInvalidBloc)
}

func TestShowCommand(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/usr/local/bin/ocfp --no-log worker enroll show --json", workerunit.ShowCommand())
}

func TestParseShown(t *testing.T) {
	t.Parallel()

	out := strings.Join([]string{
		"Welcome to the bastion",
		workerunit.ChangeMarker + " bloc",
		`{"prepared":{"bloc":"ocfp-lab-drgao","request":"r-1","fingerprint":"SHA256:abc",` +
			`"confirmation":"ABCD-EFGH","link":"https://console.example.com/x"},"later":"ignored"}`,
		"",
	}, "\n")

	shown, err := workerunit.ParseShown(out)
	require.NoError(t, err)
	assert.Equal(t, "ocfp-lab-drgao", shown.Bloc)
	assert.Equal(t, "ABCD-EFGH", shown.Confirmation)
	assert.Equal(t, "https://console.example.com/x", shown.Link)

	shown, err = workerunit.ParseShown(`{"prepared":{"bloc":"","request":"","fingerprint":"","confirmation":"","link":""},"noAddress":true}`)
	require.NoError(t, err)
	assert.True(t, shown.NoAddress)

	for _, bad := range []string{"", "no json here\n", "{not json}\n"} {
		_, err := workerunit.ParseShown(bad)
		require.ErrorIs(t, err, workerunit.ErrNoShown, bad)
	}
}

func TestRestartCommand(t *testing.T) {
	t.Parallel()

	cmd, err := workerunit.RestartCommand(testBloc)
	require.NoError(t, err)
	assert.Equal(t, "sudo systemctl try-restart bloc-worker@ocfp-lab-drgao.service", cmd)

	_, err = workerunit.RestartCommand("bad/bloc")
	require.ErrorIs(t, err, workerunit.ErrInvalidBloc)
}

func TestLoopbackCommand(t *testing.T) {
	t.Parallel()

	cmd, err := workerunit.LoopbackCommand(testBloc)
	require.NoError(t, err)
	assertBashScript(t, cmd)

	for _, want := range []string{
		"ssh-keygen -q -t ed25519 -N \"\" -C bloc-worker@ocfp-lab-drgao -f " + testDir + "/ssh/id_ed25519",
		"from=\\\"127.0.0.1,::1\\\",no-agent-forwarding,no-port-forwarding,no-X11-forwarding",
		"$HOME/.ssh/authorized_keys",
		"/etc/ssh/ssh_host_*_key.pub",
		testDir + "/ssh/known_hosts",
		"127.0.0.1",
		workerunit.ChangeMarker + " loopback",
	} {
		assert.Contains(t, cmd, want)
	}

	assert.NotContains(t, cmd, "sudo", "the loopback key and its authorization belong to the operator")
}

func TestRecord(t *testing.T) {
	t.Parallel()

	rec, err := workerunit.NewRecord(testBloc, "ubuntu")
	require.NoError(t, err)

	body, err := json.Marshal(rec)
	require.NoError(t, err)

	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))

	assert.Equal(t, map[string]any{
		"host":        "127.0.0.1",
		"port":        float64(22),
		"user":        "ubuntu",
		"key_path":    testDir + "/ssh/id_ed25519",
		"known_hosts": testDir + "/ssh/known_hosts",
		"remote_ocfp": "/usr/local/bin/ocfp",
		"owner_dir":   "/data/ocfp-owner",
		"spool_root":  testDir + "/spool",
	}, got, "the record holds exactly the fields the worker's record loader accepts")

	_, err = workerunit.NewRecord(testBloc, "root")
	require.ErrorIs(t, err, workerunit.ErrInvalidUnitParams)
}

func TestRecordCommand(t *testing.T) {
	t.Parallel()

	rec, err := workerunit.NewRecord(testBloc, "ubuntu")
	require.NoError(t, err)

	cmd, err := workerunit.RecordCommand(testBloc, rec)
	require.NoError(t, err)
	assertBashScript(t, cmd)

	match := regexp.MustCompile(`echo ([A-Za-z0-9+/=]+) \| base64 -d > `).FindStringSubmatch(cmd)
	require.Len(t, match, 2)

	body, err := base64.StdEncoding.DecodeString(match[1])
	require.NoError(t, err)

	var back workerunit.Record
	require.NoError(t, json.Unmarshal(body, &back))
	assert.Equal(t, rec, back)

	assert.Contains(t, cmd, "mv -f "+testDir+"/bastion.json.tmp "+testDir+"/bastion.json")
	assert.Contains(t, cmd, workerunit.ChangeMarker+" record")
	assert.NotContains(t, cmd, "sudo")
}

func TestChanged(t *testing.T) {
	t.Parallel()

	assert.False(t, workerunit.Changed("all quiet\n"))
	assert.True(t, workerunit.Changed("noise\n"+workerunit.ChangeMarker+" binary\n"))
	assert.False(t, workerunit.Changed("echo "+workerunit.ChangeMarker+" in the middle"))
}

// TestScriptsParse has bash check every script's syntax, so a quoting
// slip fails here and not on a bastion.
func TestScriptsParse(t *testing.T) {
	t.Parallel()

	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}

	rec, err := workerunit.NewRecord(testBloc, "ubuntu")
	require.NoError(t, err)

	unit := renderTestUnit(t)

	build := map[string]func() (string, error){
		"probe": func() (string, error) { return workerunit.ProbeCommand(testBloc) },
		"directory": func() (string, error) {
			return workerunit.DirectoryCommand(testBloc, workerunit.Probe{User: "ubuntu", Group: "ubuntu"})
		},
		"enroll":     func() (string, error) { return workerunit.EnrollCommand(testBloc, true) },
		"no address": func() (string, error) { return workerunit.EnrollCommand(testBloc, false) },
		"loopback":   func() (string, error) { return workerunit.LoopbackCommand(testBloc) },
		"ocfp state": workerunit.OCFPStateCommand,
		"record":     func() (string, error) { return workerunit.RecordCommand(testBloc, rec) },
		"unit":       func() (string, error) { return workerunit.InstallCommand(testBloc, unit) },
	}

	for name, fn := range build {
		cmd, err := fn()
		require.NoError(t, err, name)

		body := strings.TrimSuffix(strings.TrimPrefix(cmd, "bash -c '"), "'")

		out, err := exec.CommandContext(t.Context(), bashPath, "-n", "-c", body).CombinedOutput()
		require.NoError(t, err, "%s: %s", name, out)
	}
}
