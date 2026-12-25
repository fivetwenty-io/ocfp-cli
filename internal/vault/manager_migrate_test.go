package vault

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/logger"
	"github.com/fivetwenty-io/ocfp-cli/internal/output"
)

// These tests replace PATH, HOME, stdin, stdout, and stderr, which are
// process-wide, so none of them may call t.Parallel().

const (
	migrateBloc = "mybloc"

	// sharePath is where a kit keeps the unseal shares of the vault it
	// deploys, and shareValue is a planted share that no output may hold.
	sharePath  = "secret/mybloc/mgmt/openbao/vault/seal/keys"
	shareValue = "planted-unseal-share-0001"
	rootToken  = "planted-root-token-0002"

	// seedPath holds a secret that every migration copies.
	seedPath = "secret/mybloc-inception"
)

// memVault is a vault in memory with a KV v1 mount at secret/.
type memVault struct {
	mu      sync.Mutex
	data    map[string]map[string]any
	refused string
	deny    func(method, path string) bool
}

func newMemVault(t *testing.T, data map[string]map[string]any) (*memVault, string) {
	t.Helper()

	v := &memVault{mu: sync.Mutex{}, data: data, refused: "", deny: nil}
	srv := httptest.NewServer(v)
	t.Cleanup(srv.Close)

	return v, srv.URL
}

func (v *memVault) get(path, key string) any {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.data[path][key]
}

func (v *memVault) set(path, key string, value any) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.data[path][key] = value
}

func (v *memVault) put(path string, data map[string]any) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.data[path] = data
}

// refuse makes the vault deny every request for path.
func (v *memVault) refuse(path string) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.refused = path
}

// denyWhen makes the vault deny each request that deny says yes to. The
// method of a listing is LIST.
func (v *memVault) denyWhen(deny func(method, path string) bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.deny = deny
}

func (v *memVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()

	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")

	method := r.Method
	if r.URL.Query().Get("list") == "true" {
		method = "LIST"
	}

	switch {
	case v.deny != nil && v.deny(method, path):
		w.WriteHeader(http.StatusForbidden)
	case v.refused != "" && path == v.refused:
		w.WriteHeader(http.StatusForbidden)
	case path == "sys/mounts":
		answer(w, map[string]any{"secret/": map[string]any{"type": "kv", "options": map[string]any{"version": "1"}}})
	case path == "auth/token/lookup-self":
		answer(w, map[string]any{"policies": []string{"root"}})
	case r.Method == "LIST" || r.URL.Query().Get("list") == "true":
		v.list(w, path)
	case r.Method == http.MethodGet:
		if d, ok := v.data[path]; ok {
			answer(w, d)

			return
		}

		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodPut || r.Method == http.MethodPost:
		var body map[string]any

		_ = json.NewDecoder(r.Body).Decode(&body)
		v.data[path] = body

		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete:
		delete(v.data, path)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (v *memVault) list(w http.ResponseWriter, path string) {
	seen := map[string]bool{}

	for p := range v.data {
		rest, ok := strings.CutPrefix(p, path+"/")
		if !ok {
			continue
		}

		name, _, more := strings.Cut(rest, "/")
		if more {
			name += "/"
		}

		seen[name] = true
	}

	if len(seen) == 0 {
		w.WriteHeader(http.StatusNotFound)

		return
	}

	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}

	sort.Strings(names)
	answer(w, map[string]any{"keys": names})
}

func answer(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

// fakeStopScript stands in for each command that decommission stops
// things with. It records its own name and arguments in $FAKE_STOP_LOG, and
// as tmux it reports the bloc's inception vault session.
const fakeStopScript = `#!/bin/sh
name="$(basename "$0")"
printf '%s %s\n' "$name" "$*" >> "$FAKE_STOP_LOG"
if [ "$name $1" = "tmux list-sessions" ]; then
	echo "mybloc-inception-vault"
	exit 0
fi
[ "$name" = "tmux" ] && exit 0
exit 1
`

// migration is a bloc with an inception vault, a management vault, the key
// files and data of the inception vault, and one deployment repository.
type migration struct {
	mgr         *Manager
	inception   *memVault
	mgmt        *memVault
	vaultDir    string
	stopLog     string
	genesisLog  string
	logDir      string
	stdout      *os.File
	stderr      *os.File
	interactive bool
}

func newMigration(t *testing.T) *migration {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", filepath.Join(home, "ocfp-home"))
	t.Setenv("SAFE_TARGET", "")

	f := &migration{logDir: t.TempDir()} //nolint:exhaustruct // the rest is set below

	var inceptionURL, mgmtURL string

	f.inception, inceptionURL = newMemVault(t, map[string]map[string]any{
		"secret/config/mybloc":    {"domain": "example.com"},
		"secret/mybloc-inception": {"seed": "inception-seed"},
		sharePath:                 {"key1": shareValue},
	})
	f.mgmt, mgmtURL = newMemVault(t, map[string]map[string]any{})

	saferc := "version: 1\ncurrent: mybloc-mgmt\nvaults:\n" +
		"  mybloc-inception:\n    url: " + inceptionURL + "\n    token: " + rootToken + "\n" +
		"  mybloc-mgmt:\n    url: " + mgmtURL + "\n    token: test-target-token\n"
	require.NoError(t, os.WriteFile(filepath.Join(home, ".saferc"), []byte(saferc), 0o600))

	blocDir, err := config.OcfpBlocDir(migrateBloc)
	require.NoError(t, err)

	f.vaultDir = filepath.Join(blocDir, "vault")
	require.NoError(t, os.MkdirAll(filepath.Join(f.vaultDir, "data"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(f.vaultDir, "data", "vault.db"), []byte("data"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(f.vaultDir, "root.key"), []byte(rootToken), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(f.vaultDir, "unseal.keys"), []byte(shareValue), 0o600))

	f.genesisLog = installFakeGenesis(t)
	f.stopLog = installFakeStops(t)

	deployments := t.TempDir()
	makeGenesisRepo(t, filepath.Join(deployments, "bosh"))
	t.Setenv("DEPLOYMENTS_DIR", deployments)

	oldSleep, oldTerminal := sleepFn, stdinIsTerminal
	sleepFn = func(time.Duration) {}
	stdinIsTerminal = func() bool { return f.interactive }

	t.Cleanup(func() { sleepFn, stdinIsTerminal = oldSleep, oldTerminal })

	f.captureOutput(t)

	require.NoError(t, logger.Initialize(logger.Config{ //nolint:exhaustruct // the rest keeps its zero value
		Level: "debug", Trace: true, LogDir: f.logDir, BlocName: migrateBloc, Command: "vault", Subcommand: "migrate",
	}))
	t.Cleanup(func() { _ = logger.Initialize(logger.Config{NoLog: true}) }) //nolint:exhaustruct // logs nowhere

	f.mgr = newTargetTestManager(migrateBloc)
	f.mgr.logger = logger.Get()
	f.mgr.startTime = time.Now()
	f.connect(t)

	return f
}

// connect points the manager's own client where NewManagerFromEnv would:
// at the management vault once the migration is recorded, and at the
// inception vault until then.
func (f *migration) connect(t *testing.T) {
	t.Helper()

	target := targetNamesOf(t, migrateBloc)[0]

	client, err := f.mgr.createClientForTarget(target)
	require.NoError(t, err)

	f.mgr.client, f.mgr.safe = client, NewSafe(client)
}

func installFakeStops(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	for _, name := range []string{"tmux", "ps", "lsof", "pgrep", "pkill"} {
		//nolint:gosec // the fake must be executable to stand in for the command
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(fakeStopScript), 0o755))
	}

	log := filepath.Join(t.TempDir(), "stops.log")

	t.Setenv("FAKE_STOP_LOG", log)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	return log
}

func (f *migration) captureOutput(t *testing.T) {
	t.Helper()

	dir := t.TempDir()

	for _, c := range []struct {
		name string
		std  **os.File
		kept **os.File
	}{{"stdout", &os.Stdout, &f.stdout}, {"stderr", &os.Stderr, &f.stderr}} {
		file, err := os.Create(filepath.Join(dir, c.name)) //nolint:gosec // test-owned temp file
		require.NoError(t, err)

		old := *c.std
		*c.std, *c.kept = file, file

		t.Cleanup(func() {
			*c.std = old
			_ = file.Close()
		})
	}
}

// typed makes the run interactive, with answers as what the operator types.
func (f *migration) typed(t *testing.T, answers string) {
	t.Helper()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	_, err = io.WriteString(w, answers)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	old := os.Stdin
	os.Stdin = r
	f.interactive = true

	t.Cleanup(func() {
		os.Stdin = old
		_ = r.Close()
	})
}

func readAll(t *testing.T, path string) string {
	t.Helper()

	b, err := os.ReadFile(path) //nolint:gosec // test-owned temp file
	if os.IsNotExist(err) {
		return ""
	}

	require.NoError(t, err)

	return string(b)
}

func (f *migration) shown(t *testing.T) string {
	t.Helper()

	return readAll(t, f.stdout.Name()) + readAll(t, f.stderr.Name())
}

func (f *migration) requireKept(t *testing.T) {
	t.Helper()

	assert.Empty(t, readAll(t, f.stopLog), "no command that stops a vault may run")

	for _, name := range []string{"root.key", "unseal.keys", filepath.Join("data", "vault.db")} {
		assert.FileExists(t, filepath.Join(f.vaultDir, name))
	}

	assert.Equal(t, shareValue, f.inception.get(sharePath, "key1"), "the inception vault keeps its secrets")
}

func (f *migration) requireRemoved(t *testing.T) {
	t.Helper()

	assert.Contains(t, readAll(t, f.stopLog), "tmux kill-session -t mybloc-inception-vault")

	for _, name := range []string{"root.key", "unseal.keys", "data"} {
		assert.NoFileExists(t, filepath.Join(f.vaultDir, name))
		assert.NoDirExists(t, filepath.Join(f.vaultDir, name))
	}
}

// requireFinished checks that the secrets were copied without the plain
// unseal shares, the migration was recorded, and the deployment
// repositories were pointed at the new vault.
func (f *migration) requireFinished(t *testing.T) {
	t.Helper()

	assert.Equal(t, "inception-seed", f.mgmt.get(seedPath, "seed"))
	assert.Nil(t, f.mgmt.get(sharePath, "key1"), "the management vault must not hold its own plain shares")
	f.requireToldOfShares(t)
	assert.True(t, migratedOf(t, migrateBloc))
	assert.Len(t, readGenesisCalls(t, f.genesisLog), 1)
}

// requireToldOfShares checks that the command said what it does not do with
// the unseal shares, and what follows from that.
func (f *migration) requireToldOfShares(t *testing.T) {
	t.Helper()

	shown := f.shown(t)
	for _, s := range []string{"Not copied: " + sharePath, "seals no unseal share to its holder", "VAULT_SHARES_MISSING", "vault.mgmt.migrate"} {
		assert.Contains(t, shown, s)
	}
}

func TestMigrateSpeaksOfTheSharesBeforeItStarts(t *testing.T) {
	f := newMigration(t)
	f.mgmt.put("secret/config/mybloc", map[string]any{"domain": "another.example.com"})

	//nolint:exhaustruct // zero is off
	require.Error(t, f.mgr.Migrate(&MigrateOptions{Force: true}))
	assert.False(t, migratedOf(t, migrateBloc))
	f.requireToldOfShares(t)
}

func TestMigrateKeepsTheInceptionVaultUntilTheSharesAreSaidToBeSaved(t *testing.T) {
	for name, tc := range map[string]struct {
		opts    MigrateOptions
		answers string
	}{
		"force alone":                   {MigrateOptions{Force: true}, ""},           //nolint:exhaustruct // zero is off
		"force alone at a terminal":     {MigrateOptions{Force: true}, "yes\nyes\n"}, //nolint:exhaustruct // zero is off
		"no flag and no terminal":       {MigrateOptions{}, ""},                      //nolint:exhaustruct // zero is off
		"answered no":                   {MigrateOptions{}, "no\nyes\n"},             //nolint:exhaustruct // zero is off
		"answered with an empty line":   {MigrateOptions{}, "\n"},                    //nolint:exhaustruct // zero is off
		"input ended before any answer": {MigrateOptions{}, "-"},                     //nolint:exhaustruct // zero is off
		"answered with more than yes":   {MigrateOptions{}, "yes maybe\n"},           //nolint:exhaustruct // zero is off
	} {
		t.Run(name, func(t *testing.T) {
			f := newMigration(t)
			if tc.answers != "" {
				f.typed(t, strings.TrimPrefix(tc.answers, "-"))
			}

			opts := tc.opts
			opts.OutputMode = output.ModeConcise

			require.NoError(t, f.mgr.Migrate(&opts))

			f.requireKept(t)
			f.requireFinished(t)

			shown := f.shown(t)
			assert.Contains(t, shown, "Kept the inception vault mybloc-inception")
			assert.Contains(t, shown, "ocfp vault migrate --unseal-shares-saved")

			// Shares that only the inception vault holds are outside the
			// management vault, and would be lost with it.
			assert.Contains(t, shown, "outside both vaults")
		})
	}
}

func TestMigrateRemovesTheInceptionVaultOnceTheSharesAreSaidToBeSaved(t *testing.T) {
	for name, tc := range map[string]struct {
		opts    MigrateOptions
		answers string
	}{
		"both flags":                  {MigrateOptions{Force: true, UnsealSharesSaved: true}, ""}, //nolint:exhaustruct // zero is off
		"flag and a confirmation":     {MigrateOptions{UnsealSharesSaved: true}, "yes\n"},         //nolint:exhaustruct // zero is off
		"question and a confirmation": {MigrateOptions{}, "yes\nyes\n"},                           //nolint:exhaustruct // zero is off
	} {
		t.Run(name, func(t *testing.T) {
			f := newMigration(t)
			if tc.answers != "" {
				f.typed(t, tc.answers)
			}

			opts := tc.opts
			opts.OutputMode = output.ModeConcise

			require.NoError(t, f.mgr.Migrate(&opts))

			f.requireRemoved(t)
			f.requireFinished(t)
			assert.NotContains(t, f.shown(t), "Kept the inception vault")
		})
	}
}

func TestMigrateFinishesWhenTheRemovalIsDeclined(t *testing.T) {
	f := newMigration(t)
	f.typed(t, "no\n")

	require.NoError(t, f.mgr.Migrate(&MigrateOptions{UnsealSharesSaved: true, OutputMode: output.ModeConcise})) //nolint:exhaustruct // zero is off

	f.requireKept(t)
	f.requireFinished(t)
	assert.Contains(t, f.shown(t), "Kept the inception vault mybloc-inception")
}

func TestMigrateWithoutATerminalNeedsForceToRemove(t *testing.T) {
	f := newMigration(t)

	//nolint:exhaustruct // zero is off
	err := f.mgr.Migrate(&MigrateOptions{UnsealSharesSaved: true, OutputMode: output.ModeConcise})
	require.ErrorIs(t, err, ErrNonInteractiveConfirmation)
	assert.ErrorContains(t, err, "--force")
	f.requireKept(t)
}

func TestMigrateDryRunSaysWhetherTheInceptionVaultWouldStay(t *testing.T) {
	for name, tc := range map[string]struct {
		saved bool
		want  string
	}{
		"not saved": {false, "would keep the inception vault mybloc-inception"},
		"saved":     {true, "would remove the inception vault mybloc-inception"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMigration(t)

			//nolint:exhaustruct // zero is off
			require.NoError(t, f.mgr.Migrate(&MigrateOptions{
				DryRun: true, Force: true, UnsealSharesSaved: tc.saved, OutputMode: output.ModeConcise,
			}))

			f.requireKept(t)
			assert.Contains(t, f.shown(t), tc.want)
			assert.False(t, migratedOf(t, migrateBloc))
		})
	}
}

func TestMigrateSaysTheSnapshotHoldsSecretsAndWhenToRemoveIt(t *testing.T) {
	for name, saved := range map[string]bool{"kept": false, "removed": true} {
		t.Run(name, func(t *testing.T) {
			f := newMigration(t)

			//nolint:exhaustruct // zero is off
			require.NoError(t, f.mgr.Migrate(&MigrateOptions{Force: true, UnsealSharesSaved: saved, OutputMode: output.ModeConcise}))

			snapshots, err := filepath.Glob(filepath.Join(f.vaultDir, "snapshots", "inception", "*.json"))
			require.NoError(t, err)
			require.Len(t, snapshots, 1)

			shown := f.shown(t)
			assert.Contains(t, shown, snapshots[0])
			assert.Contains(t, shown, "plain text")
			assert.Contains(t, shown, "unseal shares")
			assert.Contains(t, shown, "only after")
			assert.NotContains(t, shown+f.logged(t), "safely deleted")
		})
	}
}

// The snapshot is on disk whether or not the last step works, so the
// operator hears about it either way.
func TestMigrateNamesTheSnapshotWhenTheLastStepFails(t *testing.T) {
	f := newMigration(t)
	t.Setenv("DEPLOYMENTS_DIR", t.TempDir())

	//nolint:exhaustruct // zero is off
	err := f.mgr.Migrate(&MigrateOptions{Force: true, OutputMode: output.ModeConcise})
	require.ErrorIs(t, err, ErrNoGenesisRepos)
	assert.Contains(t, f.shown(t), "plain text")
}

func (f *migration) logged(t *testing.T) string {
	t.Helper()

	_ = logger.Get().Sync()

	var all strings.Builder

	require.NoError(t, filepath.WalkDir(f.logDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			all.WriteString(readAll(t, path))
		}

		return err
	}))

	return all.String()
}

func TestMigrateNeverShowsAShareOrAKey(t *testing.T) {
	for _, mode := range []output.Mode{output.ModeInteractive, output.ModeConcise, output.ModeJSON, output.ModeYAML} {
		for name, saved := range map[string]bool{"kept": false, "removed": true} {
			t.Run(fmt.Sprintf("mode %d %s", mode, name), func(t *testing.T) {
				f := newMigration(t)

				//nolint:exhaustruct // zero is off
				require.NoError(t, f.mgr.Migrate(&MigrateOptions{Force: true, UnsealSharesSaved: saved, OutputMode: mode}))

				logged := f.logged(t)
				require.Contains(t, logged, "Starting vault migration", "the log must be the one this run wrote")

				for _, secret := range []string{shareValue, rootToken, "inception-seed"} {
					assert.NotContains(t, f.shown(t), secret)
					assert.NotContains(t, logged, secret)
				}
			})
		}
	}
}

// A JSON or YAML run keeps its messages off stdout, which holds the data.
func TestMigrateKeepsMessagesOffStructuredOutput(t *testing.T) {
	f := newMigration(t)

	//nolint:exhaustruct // zero is off
	require.NoError(t, f.mgr.Migrate(&MigrateOptions{Force: true, OutputMode: output.ModeJSON}))

	for _, line := range strings.Split(strings.TrimSpace(readAll(t, f.stdout.Name())), "\n") {
		assert.True(t, json.Valid([]byte(line)), "stdout holds a line that is not JSON: %s", line)
	}

	assert.Contains(t, readAll(t, f.stderr.Name()), "Kept the inception vault")
}

// Only the management vault's own shares stay behind. Another env's vault
// may keep its shares in the vault that moves, and an earlier migration may
// have copied the management vault's, which this one neither compares nor
// removes.
func TestMigrateLeavesOutOnlyTheManagementVaultsOwnShares(t *testing.T) {
	const other = "secret/mybloc/ocf/openbao/vault/seal/keys"

	for _, mode := range []output.Mode{output.ModeConcise, output.ModeJSON} {
		for name, recorded := range map[string]bool{"first run": false, "recorded": true} {
			t.Run(fmt.Sprintf("mode %d %s", mode, name), func(t *testing.T) {
				f := newMigration(t)
				f.inception.put(other, map[string]any{"key1": "another-vaults-share"})
				f.mgmt.put(sharePath, map[string]any{"key1": "an-older-copy"})

				if recorded {
					require.NoError(t, RecordBlocVaultMigrated(migrateBloc))
				}

				//nolint:exhaustruct // zero is off
				require.NoError(t, f.mgr.Migrate(&MigrateOptions{Force: true, OutputMode: mode}))

				assert.Equal(t, "another-vaults-share", f.mgmt.get(other, "key1"))
				assert.Equal(t, "an-older-copy", f.mgmt.get(sharePath, "key1"))
				assert.NotContains(t, f.shown(t), sharePath+":key1")
			})
		}
	}
}

func TestRecordOnlyDoesNotAskForThePlainShares(t *testing.T) {
	f := newMigration(t)
	f.mgmt.put("secret/config/mybloc", map[string]any{"domain": "example.com"})

	require.ErrorIs(t, f.mgr.RecordOnly(t.Context(), false), ErrMigrationIncomplete)
	f.requireToldOfShares(t)

	f.mgmt.put(seedPath, map[string]any{"seed": "inception-seed"})
	require.NoError(t, f.mgr.RecordOnly(t.Context(), false))
	assert.True(t, migratedOf(t, migrateBloc))
}

// The operator runs the command a second time to remove an inception vault
// that the first run kept. The management vault owns the secrets by then.
func TestMigrateAgainKeepsWhatTheManagementVaultHoldsNow(t *testing.T) {
	for _, mode := range []output.Mode{output.ModeConcise, output.ModeJSON} {
		t.Run(fmt.Sprintf("mode %d", mode), func(t *testing.T) {
			f := newMigration(t)

			//nolint:exhaustruct // zero is off
			require.NoError(t, f.mgr.Migrate(&MigrateOptions{Force: true, OutputMode: mode}))
			f.requireKept(t)

			f.mgmt.set("secret/config/mybloc", "domain", "rotated.example.com")
			f.inception.set("secret/config/mybloc", "late", "written-late")
			f.connect(t)

			//nolint:exhaustruct // zero is off
			require.NoError(t, f.mgr.Migrate(&MigrateOptions{Force: true, UnsealSharesSaved: true, OutputMode: mode}))

			f.requireRemoved(t)
			assert.Equal(t, "rotated.example.com", f.mgmt.get("secret/config/mybloc", "domain"),
				"a value changed since the migration must not go back to the inception vault's")
			assert.Equal(t, "written-late", f.mgmt.get("secret/config/mybloc", "late"))
			assert.Equal(t, "inception-seed", f.mgmt.get("secret/mybloc-inception", "seed"),
				"removing the inception vault must delete nothing from the management vault")

			shown := f.shown(t)
			assert.Contains(t, shown, "secret/config/mybloc:domain")
			assert.NotContains(t, shown+f.logged(t), "rotated.example.com")
			assert.NotContains(t, shown+f.logged(t), "written-late")
		})
	}
}

// Every key is read before the inception vault goes, so a path that cannot
// be read stops the second run too.
func TestMigrateAgainStopsAtAPathItCannotRead(t *testing.T) {
	f := newMigration(t)

	//nolint:exhaustruct // zero is off
	require.NoError(t, f.mgr.Migrate(&MigrateOptions{Force: true, OutputMode: output.ModeConcise}))
	f.connect(t)
	f.mgmt.refuse(seedPath)

	//nolint:exhaustruct // zero is off
	err := f.mgr.Migrate(&MigrateOptions{Force: true, UnsealSharesSaved: true, OutputMode: output.ModeConcise})
	require.ErrorContains(t, err, seedPath)
	f.requireKept(t)
}

// With no record of a migration, a value that differs may be newer in the
// management vault, as in a bloc migrated before the record existed. So the
// run stops before it writes anything, to either vault or to disk.
func TestMigrateWithoutARecordStopsAtAValueThatDiffers(t *testing.T) {
	for _, mode := range []output.Mode{output.ModeConcise, output.ModeJSON} {
		t.Run(fmt.Sprintf("mode %d", mode), func(t *testing.T) {
			f := newMigration(t)
			f.mgmt.put("secret/config/mybloc", map[string]any{"domain": "rotated.example.com"})

			err := f.mgr.Migrate(&MigrateOptions{DryRun: false, Force: true, UnsealSharesSaved: true, OutputMode: mode})
			require.ErrorIs(t, err, ErrMgmtVaultDiffers)
			require.ErrorContains(t, err, "secret/config/mybloc:domain")

			f.requireKept(t)
			assert.Equal(t, "rotated.example.com", f.mgmt.get("secret/config/mybloc", "domain"))
			assert.Nil(t, f.mgmt.get(seedPath, "seed"), "nothing may be copied")
			assert.False(t, migratedOf(t, migrateBloc))
			assert.Empty(t, readGenesisCalls(t, f.genesisLog))
			assert.NoDirExists(t, filepath.Join(f.vaultDir, "snapshots"))

			for _, value := range []string{"rotated.example.com", "example.com"} {
				assert.NotContains(t, err.Error()+f.shown(t)+f.logged(t), value)
			}
		})
	}
}

// A first run that stopped partway left equal keys behind, which the next
// run may pass over.
func TestMigrateWithoutARecordGoesOnPastEqualValues(t *testing.T) {
	f := newMigration(t)
	f.mgmt.put("secret/config/mybloc", map[string]any{"domain": "example.com", "own": "kept"})

	require.NoError(t, f.mgr.Migrate(&MigrateOptions{DryRun: false, Force: true, UnsealSharesSaved: false, OutputMode: output.ModeConcise}))

	f.requireFinished(t)
	assert.Equal(t, "kept", f.mgmt.get("secret/config/mybloc", "own"))
}

func TestMigrateWithoutARecordStopsAtAnInceptionPathItCannotRead(t *testing.T) {
	f := newMigration(t)
	f.inception.refuse(seedPath)

	err := f.mgr.Migrate(&MigrateOptions{DryRun: false, Force: true, UnsealSharesSaved: true, OutputMode: output.ModeConcise})
	require.ErrorContains(t, err, seedPath)

	f.inception.refuse("")
	f.requireKept(t)
	assert.False(t, migratedOf(t, migrateBloc))
}

func TestMigrateDryRunNamesTheValuesThatDiffer(t *testing.T) {
	for name, recorded := range map[string]bool{"no record": false, "recorded": true} {
		t.Run(name, func(t *testing.T) {
			f := newMigration(t)
			f.mgmt.put("secret/config/mybloc", map[string]any{"domain": "rotated.example.com"})

			if recorded {
				require.NoError(t, RecordBlocVaultMigrated(migrateBloc))
			}

			err := f.mgr.Migrate(&MigrateOptions{DryRun: true, Force: true, UnsealSharesSaved: true, OutputMode: output.ModeConcise})

			if recorded {
				require.NoError(t, err)
				assert.Contains(t, f.shown(t), "secret/config/mybloc:domain")
			} else {
				require.ErrorIs(t, err, ErrMgmtVaultDiffers)
				require.ErrorContains(t, err, "secret/config/mybloc:domain")
			}

			assert.Nil(t, f.mgmt.get(seedPath, "seed"))
		})
	}
}

// Every run writes a snapshot, so the closing message covers them all.
func TestMigrateNamesTheDirectoryOfEverySnapshot(t *testing.T) {
	f := newMigration(t)

	require.NoError(t, f.mgr.Migrate(&MigrateOptions{DryRun: false, Force: true, UnsealSharesSaved: false, OutputMode: output.ModeConcise}))
	assert.Contains(t, f.shown(t), "every other snapshot in "+filepath.Join(f.vaultDir, "snapshots", "inception"))
}

// A migration whose earlier record cannot be read could write the inception
// vault's old values over newer ones, so it stops before it writes any.
func TestMigrateStopsAtARecordItCannotRead(t *testing.T) {
	for name, dryRun := range map[string]bool{"a run": false, "a dry run": true} {
		t.Run(name, func(t *testing.T) {
			f := newMigration(t)
			blockMarker(t, migrateBloc)

			err := f.mgr.Migrate(&MigrateOptions{DryRun: dryRun, Force: true, UnsealSharesSaved: true, OutputMode: output.ModeConcise})
			require.ErrorIs(t, err, ErrMigratedMarkerUnreadable)
			assert.Nil(t, f.mgmt.get(sharePath, "key1"))
		})
	}
}
