package cli

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/jobexec"
	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord/ownerrecordtest"
	"github.com/fivetwenty-io/ocfp-cli/internal/progress"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

// The job commands and version run once per job on a bastion, so they keep
// no command lock and write no log file.
func TestRootExemptsJobAndOwnerRecord(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"job", "owner-record", "version"} {
		if !commandTrackingDisabled(name) {
			t.Errorf("%s takes the active-command lock", name)
		}

		if !fileLogDisabled(name) {
			t.Errorf("%s writes a log file", name)
		}
	}

	for _, name := range []string{"bootstrap", "bastion", "logs"} {
		if fileLogDisabled(name) {
			t.Errorf("%s writes no log file", name)
		}
	}
}

// runRootWithStdin wires the root command as Execute does and runs it with
// stdin and args.
func runRootWithStdin(t *testing.T, stdin []byte, args ...string) (string, string, error) {
	t.Helper()

	viper.Reset()
	t.Cleanup(viper.Reset)

	flags := setupFlags()
	root := createRootCommand()
	defineFlags(root, flags)
	bindFlagsToViper(root)

	lock := &lockInfo{}
	root.PersistentPreRun = createPreRunHandler(flags.blocName, lock)
	root.PersistentPostRun = createPostRunHandler(lock)
	RegisterCommands(root)

	var stdout, stderr bytes.Buffer

	root.SetIn(bytes.NewReader(stdin))
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	root.SetContext(t.Context())

	err := root.Execute()
	releaseCommandLock(lock)

	return stdout.String(), stderr.String(), err
}

func exemptOwnerRecord() ownerrecord.Record {
	return ownerrecord.Record{
		InstallationID:  "inst-cli-01",
		Org:             "org-cli",
		Bloc:            "bloc-cli",
		OwnerInstanceID: "instance-cli-a",
		OwnerPublicKey:  ownerrecordtest.TestKey().Public().(ed25519.PublicKey),
		Epoch:           1,
		Mode:            ownerrecord.ModeLive,
		Generation:      1,
		HeadHash:        "sha256:" + strings.Repeat("ef", 32),
		SignerID:        "instance-cli-a",
		SignedAt:        time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC),
	}
}

func exemptSign(msg []byte) ([]byte, error) {
	return ed25519.Sign(ownerrecordtest.TestKey(), msg), nil
}

// TestJobCommandsWriteNothingOutsideScratch runs the job commands through
// the root, so the root's logger and command lock run as they would on a
// bastion, and checks that nothing lands in the home directories.
func TestJobCommandsWriteNothingOutsideScratch(t *testing.T) {
	home := t.TempDir()
	ocfpHome := t.TempDir()
	scratch := t.TempDir()

	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", ocfpHome)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OCFP_BLOC", "")
	t.Chdir(scratch)

	ownerDir := filepath.Join(scratch, "owner")
	spool := filepath.Join(scratch, "spool")
	r := exemptOwnerRecord()

	record, err := ownerrecord.Seal(r, exemptSign)
	require.NoError(t, err)

	recordJSON, err := json.Marshal(record)
	require.NoError(t, err)

	_, stderr, err := runRootWithStdin(t, recordJSON, "owner-record", "write", "--dir", ownerDir)
	require.NoError(t, err, "owner-record write: %s", stderr)

	payload, err := json.Marshal(jobexec.Request{
		WireContract:   progress.WireContract,
		Action:         jobexec.ActionRun,
		JobID:          "job-scratch",
		Verb:           "noop",
		InstallationID: r.InstallationID,
		InstanceID:     r.OwnerInstanceID,
		Epoch:          r.Epoch,
		Org:            r.Org,
		Bloc:           r.Bloc,
		IssuedAt:       time.Now().UTC(),
	})
	require.NoError(t, err)

	request, err := json.Marshal(jobexec.SignedRequest{
		Format:    jobexec.RequestFormatV1,
		Payload:   payload,
		Signature: ed25519.Sign(ownerrecordtest.TestKey(), jobexec.RequestSigningBytes(payload)),
	})
	require.NoError(t, err)

	_, stderr, err = runRootWithStdin(t, request, "job", "exec", "--spool-root", spool, "--owner-dir", ownerDir)
	require.NoError(t, err, "job exec: %s", stderr)

	_, err = os.Stat(filepath.Join(spool, "job-scratch", "exit.json"))
	require.NoError(t, err, "job exec did not run")

	out, stderr, err := runRootWithStdin(t, nil, "version", "--output", "json")
	require.NoError(t, err, "version: %s", stderr)
	require.True(t, json.Valid([]byte(out)), "version printed %q", out)

	for _, dir := range []string{home, ocfpHome} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)

		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}

		require.Empty(t, names, "the commands wrote into %s", dir)
	}
}

// Only bosh inventory and bosh access, of the bosh group, run without a log
// file and a command lock, so a bosh command that changes something keeps
// both.
func TestOnlyBoshInventoryAndAccessAreQuiet(t *testing.T) {
	t.Parallel()

	for _, sub := range []string{"inventory", "access"} {
		if !quietSubcommand("bosh", sub) {
			t.Errorf("bosh %s writes a log file and takes the command lock", sub)
		}
	}

	for _, c := range [][2]string{{"bosh", ""}, {"bosh", "deploy"}, {"job", "inventory"}, {"job", "access"}, {"inventory", ""}} {
		if quietSubcommand(c[0], c[1]) {
			t.Errorf("%s %s runs without a log file and the command lock", c[0], c[1])
		}
	}

	if fileLogDisabled("bosh") || commandTrackingDisabled("bosh") {
		t.Error("the whole bosh group runs without a log file or the command lock")
	}
}

// Only certificates, tree, seal-status, sealed-shares, and unseal, of the vault
// group, run without a log file and a command lock.
func TestOnlyVaultCertificatesAndTreeAreQuiet(t *testing.T) {
	t.Parallel()

	for _, sub := range []string{"certificates", "tree", "seal-status", "sealed-shares", "unseal"} {
		if !quietSubcommand("vault", sub) {
			t.Errorf("vault %s writes a log file and takes the command lock", sub)
		}
	}

	for _, c := range [][2]string{{"vault", ""}, {"vault", "populate"}, {"vault", "migrate"}, {"bosh", "tree"}, {"tree", ""}} {
		if quietSubcommand(c[0], c[1]) {
			t.Errorf("%s %s runs without a log file and the command lock", c[0], c[1])
		}
	}
}

// Only guests, of the pve group, runs without a log file and a command lock.
func TestOnlyPVEGuestsIsQuiet(t *testing.T) {
	t.Parallel()

	if !quietSubcommand("pve", "guests") {
		t.Error("pve guests writes a log file and takes the command lock")
	}

	for _, sub := range []string{"", "probe", "stemcell", "template", "unstick"} {
		if quietSubcommand("pve", sub) {
			t.Errorf("pve %s runs without a log file and the command lock", sub)
		}
	}
}

// TestPVEGuestsWritesNoLogThroughTheRoot runs pve guests through the root at
// debug level, for a bloc with no deployments here. It checks that the token
// is on neither stdout nor stderr, and that nothing is written in the home
// directories.
func TestPVEGuestsWritesNoLogThroughTheRoot(t *testing.T) {
	const secret = "root-pve-fixture-secret"

	home, ocfpHome, bin := t.TempDir(), t.TempDir(), t.TempDir()

	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", ocfpHome)
	t.Setenv("PATH", bin)

	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "OCFP_BLOC", "VAULT_ADDR", "VAULT_TOKEN"} {
		t.Setenv(name, "")
	}

	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("config", 0o700))
	require.NoError(t, os.WriteFile(filepath.Join("config", "config.yml"), []byte("blocs:\n  lab:\n    provider: pve\n    api_endpoint: https://127.0.0.1:1\n"+
		"    auth_token: ocfp@pve!cpi\n    token_secret: "+secret+"\n"), 0o600))

	stdout, stderr, err := runRootWithStdin(t, nil, "--debug", "pve", "guests", "lab")
	require.Error(t, err)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "pve guests: PVE_BLOC_UNREADABLE: ")
	require.NotContains(t, stderr, secret)

	for _, dir := range []string{home, ocfpHome} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "pve guests wrote into %s", dir)
	}
}

// TestVaultInspectWritesNoLogThroughTheRoot runs vault certificates, vault
// tree, vault seal-status, and vault sealed-shares through the root at debug level, over a KV v2 vault served
// here, with the access of the bloc's saved safe target. The vault holds a
// certificate beside its private key and a password. It checks that no
// value of the vault, and no token, is on stdout or stderr, that the vault
// is only ever read, and that no command writes in the home
// directories or changes the saved targets.
func TestVaultInspectWritesNoLogThroughTheRoot(t *testing.T) {
	const (
		secret = "root-vault-fixture-secret-93bd"
		token  = "root-vault-fixture-token"
	)

	cert, key := pemPair(t)

	values, err := json.Marshal(map[string]any{"data": map[string]any{
		"data":     map[string]string{"token": secret, "certificate": cert, "key": key, "both": key + cert},
		"metadata": map[string]any{"version": 3},
	}})
	require.NoError(t, err)

	share := sealedShare(t, secret)

	record, err := json.Marshal(map[string]any{"data": map[string]any{
		"data": map[string]string{
			"shares": "1", "threshold": "1", "handed_off_at": "2026-12-20T00:00:00Z",
			"holder1": "Holder", "fingerprint1": "0123456789ABCDEF0123456789ABCDEF01234567", "share1": share,
		},
		"metadata": map[string]any{"version": 1},
	}})
	require.NoError(t, err)

	var (
		mu     sync.Mutex
		writes []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := r.URL.Query().Get("list") == "true" || r.Method == "LIST"

		if r.Method != http.MethodGet && r.Method != "LIST" || strings.Contains(r.URL.Path, "auth/") {
			mu.Lock()
			writes = append(writes, r.Method+" "+r.URL.Path)
			mu.Unlock()
		}

		switch {
		case r.URL.Path == "/v1/sys/seal-status":
			_, _ = io.WriteString(w, `{"type":"shamir","initialized":true,"sealed":true,"t":3,"n":5,"progress":0}`)
		case r.URL.Path == "/v1/sys/mounts":
			_, _ = io.WriteString(w, `{"data":{"secret/":{"type":"kv","options":{"version":"2"}}}}`)
		case list && r.URL.Path == "/v1/secret/metadata/config/lab":
			_, _ = io.WriteString(w, `{"data":{"keys":["cpi"]}}`)
		case !list && r.URL.Path == "/v1/secret/metadata/config/lab/cpi":
			_, _ = io.WriteString(w, `{"data":{"current_version":3,"updated_time":"2026-12-01T10:00:00.5Z"}}`)
		case r.URL.Path == "/v1/secret/data/lab/mgmt/openbao/vault/seal/handoff":
			_, _ = w.Write(record)
		case r.URL.Path == "/v1/secret/data/config/lab/cpi":
			_, _ = w.Write(values)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"errors":[]}`)
		}
	}))
	t.Cleanup(srv.Close)

	home := t.TempDir()
	ocfpHome := t.TempDir()

	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", ocfpHome)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OCFP_BLOC", "")
	t.Setenv("VAULT_ADDR", "")
	t.Setenv("VAULT_TOKEN", "")
	t.Chdir(t.TempDir())

	names, err := vault.BlocSafeTargetNames("lab")
	require.NoError(t, err)

	targets := "version: 1\ncurrent: another\nvaults:\n  another:\n    url: http://127.0.0.1:1\n    token: another-token\n  " +
		names[0] + ":\n    url: " + srv.URL + "\n    token: " + token + "\n"
	saferc := filepath.Join(home, ".saferc")
	require.NoError(t, os.WriteFile(saferc, []byte(targets), 0o600))

	require.NoError(t, os.Mkdir("config", 0o700))
	require.NoError(t, os.WriteFile(filepath.Join("config", "config.yml"), []byte("blocs:\n  lab:\n    provider: pve\n    api_endpoint: https://127.0.0.1:1\n    username: fixture\n    password: fixture\n"), 0o600))

	runs := []struct {
		name  string
		stdin string
		want  string
	}{
		{"certificates", "", `"locations":[{"path":"secret/config/lab/cpi","key":"both","env":"","kit":"","chain":false},{"path":"secret/config/lab/cpi","key":"certificate","env":"","kit":"","chain":false}]}],"unread":[],"truncated":false}`},
		{"tree", `{"path":""}`, `{"path":"","folders":["secret/config/lab"],"secrets":[],"keys":[],"version":0,"updatedAt":"","truncated":false}`},
		{"tree", `{"path":"secret/config/lab/cpi"}`, `{"path":"secret/config/lab/cpi","folders":[],"secrets":[],"keys":["both","certificate","key","token"],"version":3,"updatedAt":"2026-12-01T10:00:00Z","truncated":false}`},
		{"sealed-shares", "", `"threshold":1,"handedOffAt":"2026-12-20T00:00:00Z","shares":[{"number":1,"holder":"Holder","fingerprint":"0123456789ABCDEF0123456789ABCDEF01234567","share":"` + share + `"}]}`},
		{"seal-status", "", `"vault":"inception","env":"","kit":"","sealType":"shamir","initialized":true,"sealed":true,"shares":5,"threshold":3,"progress":0}`},
	}

	for _, run := range runs {
		out, stderr, err := runRootWithStdin(t, []byte(run.stdin), "--debug", "vault", run.name, "lab")
		require.NoError(t, err, "vault %s: %s", run.name, stderr)
		require.Contains(t, out, run.want)

		for _, s := range []string{secret, token, "another-token", "PRIVATE KEY", "BEGIN", strings.Split(key, "\n")[1]} {
			require.NotContains(t, out, s)
			require.NotContains(t, stderr, s)
		}
	}

	mu.Lock()
	defer mu.Unlock()

	require.Empty(t, writes, "the vault was asked for more than a read")

	after, err := os.ReadFile(saferc)
	require.NoError(t, err)
	require.Equal(t, targets, string(after), "the saved safe targets changed")

	for dir, want := range map[string][]string{home: {".saferc"}, ocfpHome: {}} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)

		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}

		require.Equal(t, want, names, "the vault reads wrote into %s", dir)
	}
}

// pemPair makes a certificate and its private key, each as PEM.
func pemPair(t *testing.T) (string, string) {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), NotAfter: time.Now().Add(time.Hour)}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	require.NoError(t, err)

	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)

	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
}

// TestBoshInventoryWritesNothingOutsideScratch runs bosh inventory through
// the root, as a bastion's worker runs it, and checks that it writes its
// one line and nothing lands in the home directories.
func TestBoshInventoryWritesNothingOutsideScratch(t *testing.T) {
	home := t.TempDir()
	ocfpHome := t.TempDir()
	scratch := t.TempDir()
	bin := filepath.Join(scratch, "bin")

	require.NoError(t, os.MkdirAll(bin, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "genesis"), []byte("#!/bin/sh\nexit 1\n"), 0o700)) //nolint:gosec // a test script that must run

	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", ocfpHome)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OCFP_BLOC", "lab")
	t.Setenv("DEPLOYMENTS_DIR", scratch)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(scratch)

	out, stderr, err := runRootWithStdin(t, nil, "bosh", "inventory", "--output", "json")
	require.NoError(t, err, "bosh inventory: %s", stderr)
	require.Equal(t, "{\"directors\":[],\"secretsMoved\":false,\"stratosPresent\":false}\n", out)

	for _, dir := range []string{home, ocfpHome} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)

		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}

		require.Empty(t, names, "bosh inventory wrote into %s", dir)
	}
}

// TestBoshAccessWritesNoLogThroughTheRoot runs bosh access through the
// root at debug level, as a bastion's worker runs it, over a genesis that
// answers a director's exodus. It checks that stdout carries the record,
// that stderr holds no value of it, and that nothing lands in the home
// directories, so no log file holds the record either.
func TestBoshAccessWritesNoLogThroughTheRoot(t *testing.T) {
	home := t.TempDir()
	ocfpHome := t.TempDir()
	scratch := t.TempDir()
	bin := filepath.Join(scratch, "bin")
	secret := "root-fixture-secret-4f19"

	ca, err := os.ReadFile(filepath.Join("..", "commands", "testdata", "bosh-access-ca.pem"))
	require.NoError(t, err)

	exodus, err := json.Marshal(map[string]string{
		"url":                       "https://10.0.0.6:25555",
		"ca_cert":                   string(ca),
		"uaa_url":                   "https://10.0.0.6:8443",
		"uaa_ca_cert":               string(ca),
		"bloc_worker_client_id":     "root-fixture-client",
		"bloc_worker_client_secret": secret,
	})
	require.NoError(t, err)

	deployments := filepath.Join(scratch, "deployments")
	require.NoError(t, os.MkdirAll(filepath.Join(deployments, "bosh", ".genesis"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(deployments, "bosh", ".genesis", "config"), []byte("deployment_type: bosh\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(deployments, "bosh", "lab-mgmt.yml"), []byte("genesis:\n  env: lab-mgmt\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(scratch, "exodus.json"), exodus, 0o600))

	require.NoError(t, os.MkdirAll(bin, 0o750))
	script := "#!/bin/sh\ncat '" + filepath.Join(scratch, "exodus.json") + "'\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "genesis"), []byte(script), 0o700)) //nolint:gosec // a test script that must run

	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", ocfpHome)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("OCFP_BLOC", "")
	t.Setenv("DEPLOYMENTS_DIR", deployments)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(scratch)

	out, stderr, err := runRootWithStdin(t, nil, "--debug", "bosh", "access", "lab")
	require.NoError(t, err, "bosh access failed")
	require.Contains(t, out, secret, "stdout does not carry the record")
	require.Contains(t, out, `"name":"lab-mgmt"`)
	require.NotContains(t, stderr, secret)
	require.NotContains(t, stderr, "BEGIN CERTIFICATE")

	for _, dir := range []string{home, ocfpHome} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)

		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}

		require.Empty(t, names, "bosh access wrote into %s", dir)
	}
}

// A command that has reported its own failure on stderr sets the exit code,
// and the root does not print the failure a second time.
func TestReportError(t *testing.T) {
	t.Parallel()

	plain := errors.New("plain failure")
	reported := &commands.ExitError{Code: 2, Err: errors.New("OWNER_MISMATCH: already said")}

	cases := []struct {
		name  string
		err   error
		code  int
		print string
	}{
		{"plain", plain, 1, "plain failure\n"},
		{"reported", reported, 2, ""},
		{"reported and wrapped", fmt.Errorf("run: %w", reported), 2, ""},
	}

	for _, tc := range cases {
		var w bytes.Buffer

		if code := reportError(&w, tc.err); code != tc.code {
			t.Errorf("%s: exit code %d, want %d", tc.name, code, tc.code)
		}

		if w.String() != tc.print {
			t.Errorf("%s: printed %q, want %q", tc.name, w.String(), tc.print)
		}
	}
}

// TestPrintOnlyCommandsWriteNothing runs the commands that only print,
// such as completion, help, and version, through the root as a release
// build runs them, and checks that none of them leaves a log file, a
// command lock, or any ocfp directory under the home directory.
func TestPrintOnlyCommandsWriteNothing(t *testing.T) {
	home := t.TempDir()

	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("OCFP_BLOC", "")
	t.Chdir(t.TempDir())

	runs := [][]string{
		{"completion", "bash"},
		{"completion", "zsh"},
		{"completion", "fish"},
		{"completion", "powershell"},
		{"help"},
		{"help", "completion"},
		{"version"},
		{"__complete", "comp"},
		{"__completeNoDesc", "comp"},
	}

	for _, args := range runs {
		out, stderr, err := runRootWithStdin(t, nil, args...)
		require.NoError(t, err, "%v: %s", args, stderr)
		require.NotEmpty(t, out, "%v printed nothing", args)

		var written []string

		walkErr := filepath.WalkDir(home, func(path string, _ os.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if path != home {
				written = append(written, path)
			}

			return nil
		})
		require.NoError(t, walkErr)
		require.Empty(t, written, "%v wrote into the home directory", args)
	}
}

// sealedShare is share encrypted to a holder made for the test.
func sealedShare(t *testing.T, share string) string {
	t.Helper()

	e, err := openpgp.NewEntity("Holder", "", "holder@example.test", nil)
	require.NoError(t, err)

	var key bytes.Buffer

	w, err := armor.Encode(&key, openpgp.PublicKeyType, nil)
	require.NoError(t, err)
	require.NoError(t, e.Serialize(w))
	require.NoError(t, w.Close())

	h, err := vault.ReadHolder(key.Bytes())
	require.NoError(t, err)

	sealed, err := h.Seal([]byte(share))
	require.NoError(t, err)

	return sealed
}
