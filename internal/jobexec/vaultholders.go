package jobexec

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	"github.com/fivetwenty-io/ocfp-cli/internal/workerunit"
)

// verbVaultHoldersSet records the unseal share holders of the bloc's mgmt
// vault in the bloc config, which the migration's seal-handoff step reads.
// It writes each holder's public key to a file under the bloc directory,
// and names those files, in share order, as the seal_holders of the
// bloc's secrets backend entry, beside the seal_threshold.
//
// A job carries no arguments, so the request names the holders in its env.
// The value is the standard base64 of a JSON list of ASCII-armored OpenPGP
// public keys, split in order across sealHoldersPart(1), sealHoldersPart(2),
// and on, each part at most sealHoldersPartMax bytes. The threshold is in
// envSealThreshold.
//
// Only public keys may pass through this verb. It refuses any text that
// holds private key material of any kind with codeHoldersPrivateKey, and
// no refusal quotes the text it was given. Once the vault's shares have
// been handed off to a set of holders, the verb refuses any other set,
// and there is no force: the shares already sit sealed to those keys. The
// same holders again change nothing.
const verbVaultHoldersSet = "vault.holders.set"

// The request variables. The holders' parts are envSealHoldersPrefix
// followed by a two-digit part number from 01 to sealHoldersParts.
const (
	envSealHoldersPrefix = "OCFP_SEAL_HOLDERS_"
	envSealThreshold     = "OCFP_SEAL_THRESHOLD"
)

// The limits on what the request carries. A part is at most the largest
// env value a requester may send, and sealHoldersParts of them carry ten
// armored RSA-4096 public keys with room to spare.
const (
	sealHoldersParts   = 48
	sealHoldersPartMax = 1024
	sealHoldersMax     = 10
)

// The codes the verb refuses with. Each belongs to one step, and none of
// them ever changes once it ships.
const (
	// codeHoldersInvalid is a request whose holders cannot be read: a
	// missing or broken encoding, a gap in the parts, a key that is not one
	// OpenPGP public key that can encrypt, a key named twice, or more than
	// sealHoldersMax keys.
	codeHoldersInvalid = "VAULT_HOLDERS_INVALID"

	// codeHoldersPrivateKey is a request that holds private key material.
	// The verb reads none of it, writes none of it, and quotes none of it.
	codeHoldersPrivateKey = "VAULT_HOLDERS_PRIVATE_KEY"

	// codeHoldersThreshold is a threshold that is missing, is not a whole
	// number, is below one, exceeds the number of holders, or is one when
	// there is more than one holder, which the vault does not allow.
	codeHoldersThreshold = "VAULT_HOLDERS_THRESHOLD"

	// codeHoldersConfigMissing is a bloc that this host's enrollment does
	// not name, or whose config cannot be loaded.
	codeHoldersConfigMissing = "VAULT_HOLDERS_CONFIG_MISSING"

	// codeHoldersBusy is a bloc whose mgmt vault another run holds, such as
	// a migration under way.
	codeHoldersBusy = "VAULT_HOLDERS_BUSY"

	// codeHoldersHandedOff is a vault whose shares were already handed off
	// to other holders, or under another threshold.
	codeHoldersHandedOff = "VAULT_HOLDERS_HANDED_OFF"

	// codeHoldersWriteFailed is any failure to write the key files or the
	// bloc config.
	codeHoldersWriteFailed = "VAULT_HOLDERS_WRITE_FAILED"
)

// holdersBudget is how long the verb has to stop once a cancel arrives. It
// only writes small local files.
const holdersBudget = 30 * time.Second

// The step the verb runs after render.
const holdersStepWrite = "write"

// vaultState is the directory under ocfp's state home that holds the
// state of each bloc's mgmt vault env, which vault.mgmt.create and
// vault.mgmt.migrate share.
const vaultState = "vault"

// holdersDir is the directory under the bloc directory that holds the
// holders' key files.
const holdersDir = "seal-holders"

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbVaultHoldersSet, cancelBudget: holdersBudget, run: runVaultHoldersSet})

// sealHoldersPart is the request variable that carries part n of the
// holders.
func sealHoldersPart(n int) string { return fmt.Sprintf("%s%02d", envSealHoldersPrefix, n) }

// sealHoldersEnvNames lists every request variable the verb reads.
func sealHoldersEnvNames() []string {
	out := make([]string, 0, sealHoldersParts+1)
	for n := 1; n <= sealHoldersParts; n++ {
		out = append(out, sealHoldersPart(n))
	}

	return append(out, envSealThreshold)
}

// holdersSet is the verb, with what it reads from its host made explicit.
type holdersSet struct {
	// stateHome is ocfp's state home on the bastion.
	stateHome string

	// bloc reads the bloc this host serves from its enrollment, and env
	// reads a request variable.
	bloc func() (string, error)
	env  func(string) string

	// config loads the bloc config, and blocDir finds the bloc's directory.
	config  func(bloc string) (*config.Config, error)
	blocDir func(bloc string) (string, error)
}

// holdersRun is one run of the verb.
type holdersRun struct {
	*blocRun

	s holdersSet

	bloc      string
	cfg       *config.Config
	keys      [][]byte
	holders   []vault.Holder
	threshold int
}

// runVaultHoldersSet records the holders the request names for the bloc of
// the host it runs on.
func runVaultHoldersSet(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostHoldersSet().run(ctx, j)
}

// run runs the verb's steps: render, and write.
func (s holdersSet) run(ctx context.Context, j Job) (int, error) {
	x := &holdersRun{blocRun: newBlocRun(blocDeploy{}, blocKind{verb: verbVaultHoldersSet, state: vaultState}, j), s: s}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, codedStep(codeHoldersConfigMissing, x.render)},
		{holdersStepWrite, codedStep(codeHoldersWriteFailed, x.write)},
	})
}

// render reads and checks the holders and the threshold, and reads the
// bloc and its config. It writes nothing.
func (x *holdersRun) render(context.Context) (string, int, error) {
	keys, err := decodeHolders(x.s.env)
	if err != nil {
		return "", 0, err
	}

	x.holders, err = readHolderKeys(keys)
	if err != nil {
		return "", 0, err
	}

	x.keys = keys

	x.threshold, err = holdersThreshold(x.s.env(envSealThreshold), len(keys))
	if err != nil {
		return "", 0, err
	}

	x.bloc, err = x.s.bloc()
	if err != nil {
		return "", 0, mgmtenv.Refuse(codeHoldersConfigMissing, "the bloc this host serves cannot be read from its enrollment: %s", quote(err.Error()))
	}

	x.cfg, err = x.s.config(x.bloc)
	if err != nil {
		return "", 0, mgmtenv.Refuse(codeHoldersConfigMissing, "the bloc config of %s cannot be loaded", x.bloc)
	}

	return fmt.Sprintf("%d seal holders with threshold %d for %s", len(keys), x.threshold, x.bloc), 0, nil
}

// decodeHolders joins the request's parts and decodes the list of armored
// keys they carry.
func decodeHolders(env func(string) string) ([][]byte, error) {
	var joined strings.Builder

	n := 1
	for ; n <= sealHoldersParts; n++ {
		part := env(sealHoldersPart(n))
		if part == "" {
			break
		}

		if len(part) > sealHoldersPartMax {
			return nil, mgmtenv.Refuse(codeHoldersInvalid, "%s is longer than %d bytes", sealHoldersPart(n), sealHoldersPartMax)
		}

		joined.WriteString(part)
	}

	if n == 1 {
		return nil, mgmtenv.Refuse(codeHoldersInvalid, "the request names no seal holders in %s", sealHoldersPart(1))
	}

	for m := n + 1; m <= sealHoldersParts; m++ {
		if env(sealHoldersPart(m)) != "" {
			return nil, mgmtenv.Refuse(codeHoldersInvalid, "the request skips %s but sends %s", sealHoldersPart(n), sealHoldersPart(m))
		}
	}

	data, err := base64.StdEncoding.DecodeString(joined.String())
	if err != nil {
		return nil, mgmtenv.Refuse(codeHoldersInvalid, "the seal holders are not standard base64")
	}

	var list []string

	err = json.Unmarshal(data, &list)
	if err != nil {
		return nil, mgmtenv.Refuse(codeHoldersInvalid, "the seal holders are not a JSON list of keys")
	}

	switch {
	case len(list) == 0:
		return nil, mgmtenv.Refuse(codeHoldersInvalid, "the request names no seal holders")
	case len(list) > sealHoldersMax:
		return nil, mgmtenv.Refuse(codeHoldersInvalid, "the request names %d seal holders, and at most %d are allowed", len(list), sealHoldersMax)
	}

	keys := make([][]byte, 0, len(list))
	for _, k := range list {
		keys = append(keys, []byte(k))
	}

	return keys, nil
}

// privateMarkers are text that only private key material holds: PEM and
// OpenSSH private keys, armored OpenPGP private keys, and age identities.
//
//nolint:gochecknoglobals // a fixed list
var privateMarkers = [][]byte{[]byte("PRIVATE KEY"), []byte("AGE-SECRET-KEY-")}

// readHolderKeys checks that each key is one ASCII-armored OpenPGP public
// key that can encrypt, that none holds private key material, and that no
// key is named twice. A refusal names a key by its place in the list and
// never quotes its text.
func readHolderKeys(keys [][]byte) ([]vault.Holder, error) {
	for i, k := range keys {
		for _, m := range privateMarkers {
			if bytes.Contains(bytes.ToUpper(k), m) {
				return nil, mgmtenv.Refuse(codeHoldersPrivateKey, "holder %d is private key material, and only a public key may be given", i+1)
			}
		}
	}

	out := make([]vault.Holder, 0, len(keys))

	for i, k := range keys {
		if !isASCII(k) {
			return nil, mgmtenv.Refuse(codeHoldersInvalid, "holder %d is not an ASCII-armored key", i+1)
		}

		h, err := vault.ReadHolder(k)

		switch {
		case errors.Is(err, vault.ErrHolderPrivateKey):
			return nil, mgmtenv.Refuse(codeHoldersPrivateKey, "holder %d is private key material, and only a public key may be given", i+1)
		case err != nil:
			return nil, mgmtenv.Refuse(codeHoldersInvalid, "holder %d is not one OpenPGP public key that can encrypt", i+1)
		}

		for j, o := range out {
			if o.Fingerprint == h.Fingerprint {
				return nil, mgmtenv.Refuse(codeHoldersInvalid, "holders %d and %d are the same key %s", j+1, i+1, h.Fingerprint)
			}
		}

		out = append(out, h)
	}

	return out, nil
}

// isASCII reports whether b is printable ASCII and line breaks.
func isASCII(b []byte) bool {
	for _, c := range b {
		if c != '\n' && c != '\r' && c != '\t' && (c < 0x20 || c > 0x7e) {
			return false
		}
	}

	return true
}

// holdersThreshold reads the threshold, a whole number from one to n
// that is at least two when n is more than one.
func holdersThreshold(raw string, n int) (int, error) {
	if raw == "" || strings.TrimLeft(raw, "0123456789") != "" || len(raw) > 3 {
		return 0, mgmtenv.Refuse(codeHoldersThreshold, "the request's %s is not a whole number", envSealThreshold)
	}

	t, err := strconv.Atoi(raw)

	switch {
	case err != nil || t < 1:
		return 0, mgmtenv.Refuse(codeHoldersThreshold, "the threshold must be at least 1")
	case t > n:
		return 0, mgmtenv.Refuse(codeHoldersThreshold, "the threshold is %d, but only %d holders are named", t, n)
	case n > 1 && t < 2:
		return 0, mgmtenv.Refuse(codeHoldersThreshold, "the threshold must be at least 2 when there are %d holders", n)
	}

	return t, nil
}

// write claims the bloc's mgmt vault, checks the holders against any
// handoff, and writes the key files and the bloc config.
func (x *holdersRun) write(ctx context.Context) (string, int, error) {
	state := filepath.Join(x.s.stateHome, vaultState, x.bloc+blocenv.MgmtSuffix)

	err := x.claimVault(state)
	if err != nil {
		return "", 0, err
	}

	err = x.checkHandoff(filepath.Join(state, migrateHandoffMarkerName))
	if err != nil {
		return "", 0, err
	}

	release, err := lockConfigFile(ctx, x.s.stateHome)
	if err != nil {
		return "", 0, err
	}
	defer release()

	dir, err := x.s.blocDir(x.bloc)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("find the bloc directory of %s: %w", x.bloc, err))
	}

	paths, wrote, err := writeHolderFiles(filepath.Join(dir, holdersDir), x.keys)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	changed, err := config.SetSealHolders(x.cfg, paths, x.threshold)
	if errors.Is(err, config.ErrDeploymentEntryNotMap) {
		return "", 0, mgmtenv.Refuse(codeHoldersWriteFailed, "the %s entry under deployments of %s is a bare mode; make it a mapping with a mode key", x.cfg.SecretsBackendName(), x.bloc)
	}

	var unsafe *config.BlocEditRefusalError
	if errors.As(err, &unsafe) {
		return "", 0, mgmtenv.Refuse(codeHoldersWriteFailed, "the config file of %s was not changed, because %s; edit it on the bastion", x.bloc, unsafe.Reason)
	}

	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("record the seal holders in the bloc config of %s: %w", x.bloc, err))
	}

	for i, h := range x.holders {
		err = x.j.Log("stdout", fmt.Sprintf("holder %d: %s %s", i+1, h.Fingerprint, h.Name))
		if err != nil {
			return "", 0, err
		}
	}

	msg := fmt.Sprintf("the seal holders of %s are %d keys with threshold %d", x.bloc, len(paths), x.threshold)
	if !changed && !wrote {
		msg += "; nothing changed"
	}

	return msg, 0, nil
}

// claimVault takes the lock of the bloc's mgmt vault env, which its create
// and its migration hold, for the rest of the run. It does not wait.
func (x *holdersRun) claimVault(state string) error {
	err := os.MkdirAll(state, 0o700)
	if err != nil {
		return stepFailed(fmt.Errorf("make the state directory of %s: %w", x.bloc+blocenv.MgmtSuffix, err))
	}

	f, err := os.OpenFile(filepath.Join(state, "lock"), os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // the env's own lock under ocfp's state home
	if err != nil {
		return stepFailed(fmt.Errorf("open the lock of %s: %w", x.bloc+blocenv.MgmtSuffix, err))
	}

	err = lockOut(f)
	if err != nil {
		_ = f.Close()

		return mgmtenv.Refuse(codeHoldersBusy, "another run holds the mgmt vault of %s", x.bloc)
	}

	x.unlock = func() { unlockClose(f) }

	return nil
}

// checkHandoff refuses holders other than those the vault's shares were
// handed off to, in the same order and under the same threshold.
func (x *holdersRun) checkHandoff(marker string) error {
	data, err := os.ReadFile(marker) //nolint:gosec // the env's own marker under ocfp's state home

	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return mgmtenv.Refuse(codeHoldersHandedOff, "the handoff record of %s cannot be read, so the holders cannot be checked against it", x.bloc)
	}

	var m handoffMarker

	err = json.Unmarshal(data, &m)
	if err != nil {
		return mgmtenv.Refuse(codeHoldersHandedOff, "the handoff record of %s cannot be read, so the holders cannot be checked against it", x.bloc)
	}

	fps := make([]string, 0, len(x.holders))
	for _, h := range x.holders {
		fps = append(fps, h.Fingerprint)
	}

	if !slices.Equal(fps, m.Fingerprints) || m.Threshold != x.threshold {
		return mgmtenv.Refuse(codeHoldersHandedOff, "the shares of %s were handed off to %d holders with threshold %d at %s, and these holders differ", x.bloc, len(m.Fingerprints), m.Threshold, m.HandedOffAt)
	}

	return nil
}

// writeHolderFiles writes each key to holder-N.asc in dir, skipping a file
// that already holds it, and removes holder files numbered past the list.
// It returns the files' paths in order and whether it changed any file.
func writeHolderFiles(dir string, keys [][]byte) ([]string, bool, error) {
	err := os.MkdirAll(dir, 0o700)
	if err != nil {
		return nil, false, fmt.Errorf("make the seal holders directory: %w", err)
	}

	paths := make([]string, 0, len(keys))
	wrote := false

	for i, k := range keys {
		p := filepath.Join(dir, "holder-"+strconv.Itoa(i+1)+".asc")
		paths = append(paths, p)

		held, err := os.ReadFile(p) //nolint:gosec // the bloc's own holder file
		if err == nil && bytes.Equal(held, k) {
			continue
		}

		err = writeWhole(p, k)
		if err != nil {
			return nil, false, fmt.Errorf("write holder %d's key: %w", i+1, err)
		}

		wrote = true
	}

	for n := len(keys) + 1; n <= sealHoldersMax; n++ {
		err = os.Remove(filepath.Join(dir, "holder-"+strconv.Itoa(n)+".asc"))

		switch {
		case err == nil:
			wrote = true
		case !errors.Is(err, os.ErrNotExist):
			return nil, false, fmt.Errorf("remove the old holder %d's key: %w", n, err)
		}
	}

	return paths, wrote, nil
}

// hostHoldersSet is the verb as it runs on the bastion.
func hostHoldersSet() holdersSet {
	return holdersSet{
		stateHome: config.StateHome(),
		bloc:      func() (string, error) { return blocAt(workerunit.EtcDir) },
		env:       os.Getenv,
		config:    func(bloc string) (*config.Config, error) { return config.LoadWithParams("", bloc) },
		blocDir:   config.OcfpBlocDir,
	}
}
