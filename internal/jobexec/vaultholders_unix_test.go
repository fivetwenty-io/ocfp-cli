//go:build unix

package jobexec

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
)

// holdersFake is the verb against a state home, a bloc directory, and a
// bloc config file of the test's own.
type holdersFake struct {
	s       holdersSet
	state   string
	blocDir string
	cfgPath string
}

const holdersBlocConfig = `# the bastion's bloc
blocs:
  ocfp-lab-y:
    provider: stackit
`

func holdersFakeWith(t *testing.T, env map[string]string) *holdersFake {
	t.Helper()

	root := t.TempDir()
	f := &holdersFake{
		state:   filepath.Join(root, "state"),
		blocDir: filepath.Join(root, "data", testBlocBloc),
		cfgPath: filepath.Join(root, "config.yml"),
	}

	must(t, os.WriteFile(f.cfgPath, []byte(holdersBlocConfig), 0o600))

	f.s = holdersSet{
		stateHome: f.state,
		bloc:      func() (string, error) { return testBlocBloc, nil },
		env:       func(k string) string { return env[k] },
		config:    func(bloc string) (*config.Config, error) { return config.LoadWithParams(f.cfgPath, bloc) },
		blocDir:   func(string) (string, error) { return f.blocDir, nil },
	}

	return f
}

// armoredHolder is the armored public key of test holder i.
func armoredHolder(t *testing.T, i int) string {
	t.Helper()

	var buf bytes.Buffer

	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	must(t, err)
	must(t, testHolder(t, i).Serialize(w))
	must(t, w.Close())

	return buf.String()
}

// armoredPrivate is the armored private key of test holder i.
func armoredPrivate(t *testing.T, i int) string {
	t.Helper()

	var buf bytes.Buffer

	w, err := armor.Encode(&buf, openpgp.PrivateKeyType, nil)
	must(t, err)
	must(t, testHolder(t, i).SerializePrivate(w, nil))
	must(t, w.Close())

	return buf.String()
}

// holdersEnv encodes keys as the control plane sends them: the base64 of a
// JSON list, split across the numbered keys in parts of at most size
// bytes, beside the threshold.
func holdersEnv(t *testing.T, keys []string, threshold string, size int) map[string]string {
	t.Helper()

	data, err := json.Marshal(keys)
	must(t, err)

	payload := base64.StdEncoding.EncodeToString(data)
	env := map[string]string{envSealThreshold: threshold}

	for n := 1; payload != ""; n++ {
		cut := min(size, len(payload))
		env[sealHoldersPart(n)] = payload[:cut]
		payload = payload[cut:]
	}

	return env
}

func runHolders(t *testing.T, f *holdersFake) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := f.s.run(t.Context(), j)
	if err != nil {
		t.Fatalf("%s = %d, %v", verbVaultHoldersSet, code, err)
	}

	return code, mgmtRecordsOf(t, buf)
}

// configuredHolders loads the bloc's holders and threshold from the
// test's config file.
func configuredHolders(t *testing.T, f *holdersFake) ([]string, any) {
	t.Helper()

	cfg, err := config.LoadWithParams(f.cfgPath, testBlocBloc)
	must(t, err)

	e := cfg.Deployments.Entry(cfg.SecretsBackendName())
	if e == nil {
		return nil, nil
	}

	paths, err := sealHolderPaths(e.Raw[config.SealHoldersKey], "/home/unused")
	must(t, err)

	return paths, e.Raw[config.SealThresholdKey]
}

func TestHoldersVerbIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbVaultHoldersSet]
	if !ok || v.cancelBudget != holdersBudget || v.run == nil {
		t.Errorf("verb %s is %+v, %v", verbVaultHoldersSet, v, ok)
	}

	if verbVaultHoldersSet != "vault.holders.set" {
		t.Errorf("the verb is named %q", verbVaultHoldersSet)
	}
}

func TestHoldersRideTheRequestEnv(t *testing.T) {
	t.Parallel()

	env := map[string]string{"PATH": "/evil", envSealThreshold: "2", "OCFP_SEAL_HOLDERS_01": "a", "OCFP_SEAL_HOLDERS_48": "b", "OCFP_SEAL_HOLDERS_49": "c"}

	got := passedEnv(env)

	want := []string{"OCFP_SEAL_HOLDERS_01=a", "OCFP_SEAL_HOLDERS_48=b", envSealThreshold + "=2"}
	if !slices.Equal(got, want) {
		t.Errorf("passedEnv = %q, want %q", got, want)
	}
}

func TestHoldersSetWritesTheKeysAndTheConfig(t *testing.T) {
	t.Parallel()

	keys := []string{armoredHolder(t, 0), armoredHolder(t, 1), armoredHolder(t, 2)}
	f := holdersFakeWith(t, holdersEnv(t, keys, "2", 1024))

	code, got := runHolders(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if want := stepsOf(blocStepRender, holdersStepWrite); !slices.Equal(got.steps(), want) {
		t.Errorf("steps %q, want %q", got.steps(), want)
	}

	paths, threshold := configuredHolders(t, f)
	if len(paths) != 3 || threshold != uint64(2) {
		t.Fatalf("the config names %q with threshold %#v", paths, threshold)
	}

	for i, p := range paths {
		if want := filepath.Join(f.blocDir, "seal-holders", "holder-"+strconv.Itoa(i+1)+".asc"); p != want {
			t.Errorf("holder %d is %s, want %s", i+1, p, want)
		}

		data, err := os.ReadFile(p) //nolint:gosec // the test's own file
		must(t, err)

		if string(data) != keys[i] {
			t.Errorf("holder %d's file holds another key", i+1)
		}

		fi, err := os.Stat(p)
		must(t, err)

		if fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("holder %d's file has mode %v", i+1, fi.Mode().Perm())
		}
	}

	for i := range 3 {
		if !slices.ContainsFunc(got.logs, func(l string) bool { return strings.Contains(l, fingerprintOf(t, i)) }) {
			t.Errorf("the logs do not name holder %d's fingerprint: %q", i+1, got.logs)
		}
	}

	// The same holders again change nothing.
	before, err := os.ReadFile(f.cfgPath)
	must(t, err)

	code, got = runHolders(t, f)
	if code != 0 {
		t.Fatalf("the repeat exit code %d: %q", code, got.logs)
	}

	after, err := os.ReadFile(f.cfgPath)
	must(t, err)

	if !bytes.Equal(before, after) {
		t.Error("the repeat rewrote the bloc config")
	}

	if msg := got.finished(holdersStepWrite).Message; !strings.Contains(msg, "nothing changed") {
		t.Errorf("the repeat says %q", msg)
	}
}

func TestHoldersSetReplacesHoldersBeforeAHandoff(t *testing.T) {
	t.Parallel()

	f := holdersFakeWith(t, holdersEnv(t, []string{armoredHolder(t, 0), armoredHolder(t, 1)}, "2", 1024))

	code, got := runHolders(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	f.s.env = func(k string) string { return holdersEnv(t, []string{armoredHolder(t, 2)}, "1", 1024)[k] }

	code, got = runHolders(t, f)
	if code != 0 {
		t.Fatalf("the second exit code %d: %q", code, got.logs)
	}

	paths, threshold := configuredHolders(t, f)
	if len(paths) != 1 || threshold != uint64(1) {
		t.Fatalf("the config names %q with threshold %#v", paths, threshold)
	}

	data, err := os.ReadFile(paths[0])
	must(t, err)

	if string(data) != armoredHolder(t, 2) {
		t.Error("holder 1's file holds the old key")
	}
}

func TestHoldersSetRefusesBadKeys(t *testing.T) {
	t.Parallel()

	one, two := armoredHolder(t, 0), armoredHolder(t, 1)

	tooMany := make([]string, 0, sealHoldersMax+1)
	for range sealHoldersMax + 1 {
		tooMany = append(tooMany, one)
	}

	payload := func(s string) map[string]string {
		return map[string]string{envSealThreshold: "1", sealHoldersPart(1): s}
	}

	for name, tc := range map[string]struct {
		env  map[string]string
		code string
	}{
		"no keys":        {map[string]string{envSealThreshold: "1"}, codeHoldersInvalid},
		"a gap":          {map[string]string{envSealThreshold: "1", sealHoldersPart(1): "W10=", sealHoldersPart(3): "W10="}, codeHoldersInvalid},
		"not base64":     {payload("not base64!"), codeHoldersInvalid},
		"not a list":     {payload(base64.StdEncoding.EncodeToString([]byte(`{"a":1}`))), codeHoldersInvalid},
		"an empty list":  {payload(base64.StdEncoding.EncodeToString([]byte(`[]`))), codeHoldersInvalid},
		"no key":         {holdersEnv(t, []string{"hello"}, "1", 1024), codeHoldersInvalid},
		"two in one":     {holdersEnv(t, []string{one + two}, "1", 1024), codeHoldersInvalid},
		"the same key":   {holdersEnv(t, []string{one, one}, "2", 1024), codeHoldersInvalid},
		"too many":       {holdersEnv(t, tooMany, "2", 1024), codeHoldersInvalid},
		"a private key":  {holdersEnv(t, []string{one, armoredPrivate(t, 1)}, "2", 1024), codeHoldersPrivateKey},
		"an ssh key":     {holdersEnv(t, []string{"-----BEGIN OPENSSH PRIVATE KEY-----\nb3Blbg==\n-----END OPENSSH PRIVATE KEY-----\n"}, "1", 1024), codeHoldersPrivateKey},
		"an age key":     {holdersEnv(t, []string{"AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ"}, "1", 1024), codeHoldersPrivateKey},
		"too few keys":   {holdersEnv(t, []string{one, two}, "3", 1024), codeHoldersThreshold},
		"no threshold":   {holdersEnv(t, []string{one, two}, "", 1024), codeHoldersThreshold},
		"threshold 0":    {holdersEnv(t, []string{one}, "0", 1024), codeHoldersThreshold},
		"threshold +2":   {holdersEnv(t, []string{one, two}, "+2", 1024), codeHoldersThreshold},
		"threshold 1/2":  {holdersEnv(t, []string{one, two}, "1", 1024), codeHoldersThreshold},
		"a non-ascii":    {holdersEnv(t, []string{strings.Replace(one, "PGP", "PGP é", 1)}, "1", 1024), codeHoldersInvalid},
		"a part too big": {holdersEnv(t, []string{one, two, armoredHolder(t, 2)}, "2", sealHoldersPartMax+1), codeHoldersInvalid},
	} {
		f := holdersFakeWith(t, tc.env)

		code, got := runHolders(t, f)
		wantRefused(t, code, got, blocStepRender, tc.code)

		msg := got.finished(blocStepRender).Message
		if strings.Contains(msg, "BEGIN") || strings.Contains(msg, "AGE-SECRET") {
			t.Errorf("%s: the refusal quotes key text: %q", name, msg)
		}

		if _, err := os.Stat(f.blocDir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the refusal wrote the bloc directory", name)
		}

		if paths, _ := configuredHolders(t, f); paths != nil {
			t.Errorf("%s: the refusal wrote holders %q", name, paths)
		}
	}
}

func TestHoldersSetRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	env := holdersEnv(t, []string{armoredHolder(t, 0)}, "1", 1024)

	f := holdersFakeWith(t, env)
	f.s.bloc = func() (string, error) { return "", errors.New("no bloc file") }

	code, got := runHolders(t, f)
	wantRefused(t, code, got, blocStepRender, codeHoldersConfigMissing)

	f = holdersFakeWith(t, env)
	f.s.config = func(string) (*config.Config, error) { return nil, errors.New("no such bloc") }

	code, got = runHolders(t, f)
	wantRefused(t, code, got, blocStepRender, codeHoldersConfigMissing)
}

// writeHandoffMarker records a handoff of the vault's shares to the test
// holders at idx, as the migration's seal-handoff step does.
func writeHandoffMarker(t *testing.T, f *holdersFake, threshold int, idx ...int) {
	t.Helper()

	m := handoffMarker{Path: "secret/x", Shares: len(idx), Threshold: threshold, HandedOffAt: "2026-12-10T00:00:00Z"}
	for _, i := range idx {
		m.Fingerprints = append(m.Fingerprints, fingerprintOf(t, i))
	}

	data, err := json.Marshal(m)
	must(t, err)

	dir := filepath.Join(f.state, "vault", testBlocBloc+blocenv.MgmtSuffix)
	must(t, os.MkdirAll(dir, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, migrateHandoffMarkerName), data, 0o600))
}

func TestHoldersSetRefusesOtherHoldersAfterAHandoff(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		threshold int
		idx       []int
	}{
		"other keys":      {2, []int{0, 2}},
		"another order":   {2, []int{1, 0}},
		"more holders":    {2, []int{0, 1, 2}},
		"other threshold": {1, []int{0, 1}},
	} {
		f := holdersFakeWith(t, holdersEnv(t, []string{armoredHolder(t, 0), armoredHolder(t, 1)}, "2", 1024))
		writeHandoffMarker(t, f, tc.threshold, tc.idx...)

		code, got := runHolders(t, f)
		wantRefused(t, code, got, holdersStepWrite, codeHoldersHandedOff)

		if paths, _ := configuredHolders(t, f); paths != nil {
			t.Errorf("%s: the refusal wrote holders %q", name, paths)
		}
	}
}

func TestHoldersSetTakesTheHoldersOfAHandoff(t *testing.T) {
	t.Parallel()

	f := holdersFakeWith(t, holdersEnv(t, []string{armoredHolder(t, 0), armoredHolder(t, 1)}, "2", 1024))
	writeHandoffMarker(t, f, 2, 0, 1)

	code, got := runHolders(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	if paths, _ := configuredHolders(t, f); len(paths) != 2 {
		t.Errorf("the config names %q", paths)
	}
}

func TestHoldersSetRefusesAnUnreadableHandoff(t *testing.T) {
	t.Parallel()

	f := holdersFakeWith(t, holdersEnv(t, []string{armoredHolder(t, 0)}, "1", 1024))

	dir := filepath.Join(f.state, "vault", testBlocBloc+blocenv.MgmtSuffix)
	must(t, os.MkdirAll(dir, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, migrateHandoffMarkerName), []byte("{not json"), 0o600))

	code, got := runHolders(t, f)
	wantRefused(t, code, got, holdersStepWrite, codeHoldersHandedOff)
}

func TestHoldersSetRefusesWhileTheVaultEnvIsLocked(t *testing.T) {
	t.Parallel()

	f := holdersFakeWith(t, holdersEnv(t, []string{armoredHolder(t, 0)}, "1", 1024))

	dir := filepath.Join(f.state, "vault", testBlocBloc+blocenv.MgmtSuffix)
	must(t, os.MkdirAll(dir, 0o700))

	held, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	must(t, err)

	t.Cleanup(func() { _ = held.Close() })
	must(t, lockOut(held))

	code, got := runHolders(t, f)
	wantRefused(t, code, got, holdersStepWrite, codeHoldersBusy)

	if paths, _ := configuredHolders(t, f); paths != nil {
		t.Errorf("a busy run wrote holders %q", paths)
	}
}

func TestHoldersSetReportsAWriteThatFails(t *testing.T) {
	t.Parallel()

	f := holdersFakeWith(t, holdersEnv(t, []string{armoredHolder(t, 0)}, "1", 1024))
	f.s.blocDir = func(string) (string, error) {
		return "", fmt.Errorf("two vault dirs: %w", config.ErrBlocVaultInBothDirs)
	}

	code, got := runHolders(t, f)
	wantRefused(t, code, got, holdersStepWrite, codeHoldersWriteFailed)
}

func TestHoldersSetSaysWhyItCannotRecordThem(t *testing.T) {
	t.Parallel()

	const held = holdersBlocConfig + "    deployments: {bosh: release}\n"

	f := holdersFakeWith(t, holdersEnv(t, []string{armoredHolder(t, 0)}, "1", 1024))
	must(t, os.WriteFile(f.cfgPath, []byte(held), 0o600))

	code, got := runHolders(t, f)
	wantRefused(t, code, got, holdersStepWrite, codeHoldersWriteFailed)

	if said := fmt.Sprint(got); !strings.Contains(said, "flow map") || !strings.Contains(said, "edit it on the bastion") {
		t.Errorf("the refusal says %s", said)
	}

	data, err := os.ReadFile(f.cfgPath)
	must(t, err)

	if string(data) != held {
		t.Errorf("a refused write changed the config:\n%s", data)
	}
}
