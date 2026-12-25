package jobexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// The codes the seal-handoff step refuses with.
const (
	codeMigrateNoHolders      = "VAULT_MIGRATE_NO_HOLDERS"
	codeMigrateHoldersInvalid = "VAULT_MIGRATE_HOLDERS_INVALID"
	codeMigrateSharesMissing  = "VAULT_MIGRATE_SHARES_MISSING"
	codeMigrateHandoffChanged = "VAULT_MIGRATE_HANDOFF_CHANGED"
	codeMigrateHandoffFailed  = "VAULT_MIGRATE_HANDOFF_FAILED"
)

// migrateStepHandoff seals each unseal share to its holder.
const migrateStepHandoff = "seal-handoff"

// migrateHandoffMarkerName is the file, in the env's state directory, that
// records the handoff. It names the holders' fingerprints and never a
// share.
const migrateHandoffMarkerName = "seal-handed-off"

// sealHoldersKey is the key, in the bloc config's entry for the secrets
// backend, that lists the holders' public key files in share order.
const sealHoldersKey = "seal_holders"

// holderFileMax bounds the bytes of a holder's key file.
const holderFileMax = 256 << 10

// handoffMarker is what the handoff marker records.
type handoffMarker struct {
	Path         string   `json:"path"`
	Shares       int      `json:"shares"`
	Threshold    int      `json:"threshold"`
	Fingerprints []string `json:"fingerprints"`
	HandedOffAt  string   `json:"handed_off_at"`
}

// handoffPath is where the sealed shares go in the mgmt vault, beside the
// plain shares' path, so no reader that wants plain shares finds them.
func (x *migrateRun) handoffPath() string { return x.rendered.SecretsBase + "/vault/seal/handoff" }

// handoffMarkerPath is the handoff marker's file.
func (x *migrateRun) handoffMarkerPath() string {
	return filepath.Join(x.state, migrateHandoffMarkerName)
}

// sealHandoff seals each of the vault's unseal shares to one holder's
// OpenPGP public key, in the order the bloc config lists the holders, and
// writes the sealed shares with the holders' names and fingerprints to the
// mgmt vault. It reads the plain shares from the inception vault, keeps
// them only in memory, and writes no plain share anywhere. It then reads
// the sealed shares back and records the handoff marker. A rerun for the
// same holders writes nothing, and a rerun for other holders refuses.
func (x *migrateRun) sealHandoff(ctx context.Context) (string, int, error) {
	states, err := x.states(ctx, migrateStepHandoff, codeMigrateHandoffFailed)
	if err != nil {
		return "", 0, err
	}

	holders, err := x.usableHolders(states[0], holderRefusals{none: codeMigrateNoHolders, invalid: codeMigrateHoldersInvalid})
	if err != nil {
		return "", 0, err
	}

	shares, threshold := states[0].Shares, states[0].Threshold

	path := x.handoffPath()

	held, err := x.to.GetAll(path)
	if err != nil && !errors.Is(err, vault.ErrSecretNotFound) {
		return "", 0, mgmtenv.Refuse(codeMigrateHandoffFailed, "the mgmt vault does not read %s: %s", path, quote(err.Error()))
	}

	if len(held) > 0 {
		return x.handedOffBefore(held, holders, threshold)
	}

	from := x.from
	if from == nil {
		from, err = x.openTarget(x.inception, nil)
		if err != nil {
			return "", 0, err
		}
	}

	sealed, err := sealShares(from, x.sharesPath(), holders)
	if err != nil {
		return "", 0, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	sealed["threshold"] = strconv.Itoa(threshold)
	sealed["shares"] = strconv.Itoa(shares)
	sealed["handed_off_at"] = now

	err = x.writeHandoff(path, sealed)
	if err != nil {
		return "", 0, err
	}

	err = x.recordHandoff(holders, threshold, now)
	if err != nil {
		return "", 0, err
	}

	err = x.progress(migrateStepHandoff, [][2]string{
		{"holders", strconv.Itoa(len(holders))},
		{"threshold", strconv.Itoa(threshold)},
		{"path", path},
	})
	if err != nil {
		return "", 0, err
	}

	return fmt.Sprintf("each of the %d shares is sealed to its holder's key at %s, and %d of them unseal the vault",
		shares, path, threshold), 0, nil
}

// holderRefusals are the codes one step refuses unusable holders with, and
// what its messages end with. Each code belongs to one step, so the two
// steps that check the holders share the checks and not the codes.
type holderRefusals struct {
	none, invalid, advice string
}

func (r holderRefusals) with(code, format string, args ...any) error {
	return mgmtenv.Refuse(code, "%s%s", fmt.Sprintf(format, args...), r.advice)
}

// usableHolders reads the holders and refuses any that cannot each take one
// share of the vault's key, or a threshold that is not the key's own.
func (x *migrateRun) usableHolders(seal sealState, refuse holderRefusals) ([]vault.Holder, error) {
	holders, want, err := x.readHolders(refuse)
	if err != nil {
		return nil, err
	}

	if seal.Shares != len(holders) {
		return nil, refuse.with(refuse.invalid, "the bloc config names %d holders, but the vault's key has %d shares", len(holders), seal.Shares)
	}

	if want != 0 && want != seal.Threshold {
		return nil, refuse.with(refuse.invalid, "the bloc config names a %s of %d, but the vault's key needs %d shares to unseal", config.SealThresholdKey, want, seal.Threshold)
	}

	return holders, nil
}

// readHolders reads the holders' public keys from the files the bloc
// config lists, and the threshold it names, which is zero when it names
// none. It refuses a list with none, a file it cannot read, one that
// holds a private key or no usable public key, and one key named twice.
func (x *migrateRun) readHolders(refuse holderRefusals) ([]vault.Holder, int, error) {
	paths, threshold, err := x.m.holders(x.in.Bloc)
	if err != nil {
		return nil, 0, refuse.with(refuse.invalid, "the holders in the bloc config cannot be read: %s", quote(err.Error()))
	}

	if len(paths) == 0 {
		return nil, 0, refuse.with(refuse.none, "the bloc config lists no %s, so the unseal shares have no one to go to", sealHoldersKey)
	}

	holders := make([]vault.Holder, 0, len(paths))
	seen := map[string]int{}

	for i, p := range paths {
		data, err := enroll.ReadNoFollow(filepath.Dir(p), filepath.Base(p), holderFileMax)
		if err != nil {
			return nil, 0, refuse.with(refuse.invalid, "holder %d's key file %s cannot be read", i+1, p)
		}

		h, err := vault.ReadHolder(data)
		clear(data)

		if err != nil {
			return nil, 0, refuse.with(refuse.invalid, "holder %d's key file %s: %s", i+1, p, err.Error())
		}

		if j, ok := seen[h.Fingerprint]; ok {
			return nil, 0, refuse.with(refuse.invalid, "holders %d and %d have the same key %s", j, i+1, h.Fingerprint)
		}

		seen[h.Fingerprint] = i + 1
		holders = append(holders, h)
	}

	return holders, threshold, nil
}

// handedOffBefore checks a handoff an earlier run wrote. When it is for
// the same holders in the same order and holds every sealed share, it
// records the marker if a crash left it out, and writes nothing else.
func (x *migrateRun) handedOffBefore(held map[string]any, holders []vault.Holder, threshold int) (string, int, error) {
	path := x.handoffPath()

	for i, h := range holders {
		n := strconv.Itoa(i + 1)

		if fp, _ := held["fingerprint"+n].(string); fp != h.Fingerprint {
			return "", 0, mgmtenv.Refuse(codeMigrateHandoffChanged,
				"%s holds shares sealed to other holders, so holder %d is not %s; a person removes that handoff before the shares go to new holders",
				path, i+1, h.Fingerprint)
		}

		if s, _ := held["share"+n].(string); s == "" {
			return "", 0, mgmtenv.Refuse(codeMigrateHandoffFailed, "%s lacks share%s", path, n)
		}
	}

	if _, extra := held["share"+strconv.Itoa(len(holders)+1)]; extra {
		return "", 0, mgmtenv.Refuse(codeMigrateHandoffChanged, "%s holds more sealed shares than the %d holders the bloc config names", path, len(holders))
	}

	_, err := os.Stat(x.handoffMarkerPath())
	if errors.Is(err, os.ErrNotExist) {
		at, _ := held["handed_off_at"].(string)

		err = x.recordHandoff(holders, threshold, at)
	}

	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("record the handoff: %w", err))
	}

	return fmt.Sprintf("the %d shares were sealed to the same holders before, at %s, so nothing is written", len(holders), path), 0, nil
}

// sealShares reads share 1 to n at path in from, which hold the vault's
// plain unseal shares, and seals share i to holder i. It returns the
// sealed shares and the holders' names and fingerprints, keyed as the
// handoff stores them. A plain share stays in memory only, and its bytes
// are cleared once sealed.
func sealShares(from vault.KV, path string, holders []vault.Holder) (map[string]any, error) {
	plain, err := from.GetAll(path)
	if err != nil {
		return nil, mgmtenv.Refuse(codeMigrateSharesMissing, "the inception vault does not read the unseal shares at %s", path)
	}

	var missing []string

	for i := range holders {
		k := "key" + strconv.Itoa(i+1)
		if s, ok := plain[k].(string); !ok || s == "" {
			missing = append(missing, k)
		}
	}

	if len(missing) > 0 {
		return nil, mgmtenv.Refuse(codeMigrateSharesMissing, "the unseal shares at %s lack %s", path, names(missing))
	}

	out := make(map[string]any, 3*len(holders))

	for i, h := range holders {
		n := strconv.Itoa(i + 1)
		share := []byte(plain["key"+n].(string)) //nolint:forcetypeassert // checked above

		sealed, err := h.Seal(share)
		clear(share)

		if err != nil {
			return nil, mgmtenv.Refuse(codeMigrateHandoffFailed, "share %s cannot be sealed to holder %s: %s", n, h.Fingerprint, err.Error())
		}

		out["share"+n] = sealed
		out["holder"+n] = h.Name
		out["fingerprint"+n] = h.Fingerprint
	}

	return out, nil
}

// writeHandoff writes the sealed shares to path in the mgmt vault and
// reads them back.
func (x *migrateRun) writeHandoff(path string, data map[string]any) error {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}

	for _, k := range keys {
		err := x.to.Set(path, k, data[k])
		if err != nil {
			return mgmtenv.Refuse(codeMigrateHandoffFailed, "the mgmt vault does not take %s:%s: %s", path, k, quote(err.Error()))
		}
	}

	back, err := x.to.GetAll(path)
	if err != nil {
		return mgmtenv.Refuse(codeMigrateHandoffFailed, "the mgmt vault does not read back %s: %s", path, quote(err.Error()))
	}

	var wrong []string

	for _, k := range keys {
		if !vault.SameValue(back[k], data[k]) {
			wrong = append(wrong, path+":"+k)
		}
	}

	if len(wrong) > 0 {
		return mgmtenv.Refuse(codeMigrateHandoffFailed, "the mgmt vault reads back other values for %s", names(wrong))
	}

	return nil
}

// recordHandoff writes the handoff marker, in a whole file or none.
func (x *migrateRun) recordHandoff(holders []vault.Holder, threshold int, at string) error {
	m := handoffMarker{Path: x.handoffPath(), Shares: len(holders), Threshold: threshold, HandedOffAt: at}
	for _, h := range holders {
		m.Fingerprints = append(m.Fingerprints, h.Fingerprint)
	}

	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return stepFailed(fmt.Errorf("encode the handoff marker: %w", err))
	}

	err = writeWhole(x.handoffMarkerPath(), append(data, '\n'))
	if err != nil {
		return stepFailed(fmt.Errorf("record the handoff: %w", err))
	}

	return nil
}

// writeWhole writes data to path through a file beside it that it renames
// into place, so a reader sees all of it or none.
func writeWhole(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}

	defer func() { _ = os.Remove(tmp.Name()) }()

	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}

	if cerr := tmp.Close(); err == nil {
		err = cerr
	}

	if err == nil {
		err = os.Chmod(tmp.Name(), 0o600)
	}

	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}

	if err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}

	return nil
}

// hostSealHolders lists the holder key files the bloc config names under
// its secrets backend's entry, and the seal threshold it names there.
func hostSealHolders(bloc string) ([]string, int, error) {
	cfg, err := config.LoadWithParams("", bloc)
	if err != nil {
		return nil, 0, fmt.Errorf("load the bloc config: %w", err)
	}

	entry := cfg.Deployments.Entry(cfg.SecretsBackendName())
	if entry == nil {
		return nil, 0, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return nil, 0, fmt.Errorf("find the home directory: %w", err)
	}

	paths, err := sealHolderPaths(entry.Raw[sealHoldersKey], home)
	if err != nil {
		return nil, 0, err
	}

	threshold, err := sealThresholdOf(entry.Raw[config.SealThresholdKey])
	if err != nil {
		return nil, 0, err
	}

	return paths, threshold, nil
}

// sealThresholdOf reads the seal threshold the bloc config names, which is
// zero when it names none.
func sealThresholdOf(raw any) (int, error) {
	var n int64

	switch v := raw.(type) {
	case nil:
		return 0, nil
	case uint64:
		if v > math.MaxInt32 {
			return 0, fmt.Errorf("%s is %d, which is too large", config.SealThresholdKey, v)
		}

		n = int64(v)
	case int64:
		n = v
	case int:
		n = int64(v)
	default:
		return 0, fmt.Errorf("%s is not a whole number", config.SealThresholdKey)
	}

	if n < 1 || n > math.MaxInt32 {
		return 0, fmt.Errorf("%s is %d, which is not a threshold", config.SealThresholdKey, n)
	}

	return int(n), nil
}

// sealHolderPaths reads the holder list, a list of absolute paths or
// paths under ~/, and expands ~/ to home.
func sealHolderPaths(raw any, home string) ([]string, error) {
	if raw == nil {
		return nil, nil
	}

	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s is not a list of key files", sealHoldersKey)
	}

	out := make([]string, 0, len(list))

	for i, v := range list {
		p, ok := v.(string)

		switch {
		case !ok || p == "":
			return nil, fmt.Errorf("item %d of %s is not a path", i+1, sealHoldersKey)
		case strings.HasPrefix(p, "~/"):
			p = filepath.Join(home, p[2:])
		case !filepath.IsAbs(p):
			return nil, fmt.Errorf("item %d of %s is %s, which is neither absolute nor under ~/", i+1, sealHoldersKey, p)
		}

		out = append(out, filepath.Clean(p))
	}

	return out, nil
}
