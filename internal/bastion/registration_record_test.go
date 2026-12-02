package bastion

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	gossh "golang.org/x/crypto/ssh"

	"github.com/fivetwenty-io/ocfp-cli/firstrun"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// recordVault is a bloc vault that holds fixed leaves.
type recordVault struct {
	leaves map[string]map[string]interface{}
	err    error
}

func (v *recordVault) GetAll(path string) (map[string]interface{}, error) {
	if v.err != nil {
		return nil, v.err
	}

	leaf, ok := v.leaves[path]
	if !ok {
		return nil, vault.ErrSecretNotFound
	}

	return leaf, nil
}

func (v *recordVault) SetMultiple(string, map[string]interface{}) error {
	return errors.New("the registration record never writes the vault") //nolint:err113 // a test fake
}

func vaultHolding(bloc, fingerprint string) *recordVault {
	return &recordVault{leaves: map[string]map[string]interface{}{
		vault.BastionRecordPath(bloc): {vault.BastionHostKeyFingerprintKey: fingerprint},
	}}
}

func recordSources(store *recordVault, dataHome string) RegistrationSources {
	return RegistrationSources{
		OpenVault: func(string) (vault.FirstRunVault, func(), error) { return store, func() {}, nil },
		DataHome:  dataHome,
	}
}

func TestWriteRegistrationFromRecordMatchesTheBootstrapFile(t *testing.T) {
	t.Parallel()

	signer := testEd25519Signer(t, 31)
	address := startHostKeyServer(t, signer)
	fingerprint := gossh.FingerprintSHA256(signer.PublicKey())

	viaRecord := t.TempDir()

	path, err := WriteRegistrationFromRecord(t.Context(),
		recordSources(vaultHolding(registrationBloc, fingerprint), viaRecord), registrationBloc, "pve", address)
	if err != nil {
		t.Fatal(err)
	}

	if want := filepath.Join(viaRecord, registrationBloc, RegistrationFile); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}

	viaBootstrap := t.TempDir()

	_, err = writeRegistrationFile(viaBootstrap, registrationBloc, "pve", fingerprint)
	if err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(path)                                                             // #nosec G304 -- a test's own temporary file
	want, _ := os.ReadFile(filepath.Join(viaBootstrap, registrationBloc, RegistrationFile)) // #nosec G304 -- a test's own temporary file

	if !bytes.Equal(got, want) {
		t.Errorf("the file differs from the bootstrap's:\n%s\n%s", got, want)
	}
}

func assertRegistrationRefusal(t *testing.T, err error, code string) {
	t.Helper()

	if firstrun.CodeOf(err) != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

func TestWriteRegistrationFromRecordRefusesAMismatchAndWritesNothing(t *testing.T) {
	t.Parallel()

	live := testEd25519Signer(t, 32)
	address := startHostKeyServer(t, live)
	recorded := gossh.FingerprintSHA256(testEd25519Signer(t, 33).PublicKey())
	dataHome := t.TempDir()

	_, err := WriteRegistrationFromRecord(t.Context(),
		recordSources(vaultHolding(registrationBloc, recorded), dataHome), registrationBloc, "pve", address)
	assertRegistrationRefusal(t, err, CodeRegistrationHostKeyMismatch)

	for _, fingerprint := range []string{recorded, gossh.FingerprintSHA256(live.PublicKey())} {
		if !bytes.Contains([]byte(err.Error()), []byte(fingerprint)) {
			t.Errorf("the refusal does not name %s: %v", fingerprint, err)
		}
	}

	_, statErr := os.Stat(filepath.Join(dataHome, registrationBloc))
	if !os.IsNotExist(statErr) {
		t.Errorf("a mismatch left a bloc directory behind: %v", statErr)
	}
}

func TestWriteRegistrationFromRecordRefusesAMissingRecord(t *testing.T) {
	t.Parallel()

	address := startHostKeyServer(t, testEd25519Signer(t, 34))

	for name, store := range map[string]*recordVault{
		"no leaf":    {leaves: map[string]map[string]interface{}{}},
		"no key":     {leaves: map[string]map[string]interface{}{vault.BastionRecordPath(registrationBloc): {"other": "x"}}},
		"empty key":  vaultHolding(registrationBloc, ""),
		"not a hash": vaultHolding(registrationBloc, "SHA256:short"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dataHome := t.TempDir()

			_, err := WriteRegistrationFromRecord(t.Context(),
				recordSources(store, dataHome), registrationBloc, "pve", address)
			assertRegistrationRefusal(t, err, CodeRegistrationHostKeyNotRecorded)

			entries, _ := os.ReadDir(dataHome)
			if len(entries) != 0 {
				t.Errorf("a refusal wrote %d entries", len(entries))
			}
		})
	}
}

func TestWriteRegistrationFromRecordReportsAnUnreadableVault(t *testing.T) {
	t.Parallel()

	store := &recordVault{err: errors.New("vault sealed")} //nolint:err113 // a test fake

	_, err := WriteRegistrationFromRecord(t.Context(),
		recordSources(store, t.TempDir()), registrationBloc, "pve", "127.0.0.1:1")
	if err == nil || firstrun.CodeOf(err) == CodeRegistrationHostKeyNotRecorded {
		t.Fatalf("an unreadable vault must not read as a missing record: %v", err)
	}
}

func TestWriteRegistrationFromRecordRefusesAnUnreachableBastion(t *testing.T) {
	t.Parallel()

	signer := testEd25519Signer(t, 35)
	fingerprint := gossh.FingerprintSHA256(signer.PublicKey())

	address := startHostKeyServer(t, signer)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := WriteRegistrationFromRecord(ctx,
		recordSources(vaultHolding(registrationBloc, fingerprint), t.TempDir()), registrationBloc, "pve", address)
	assertRegistrationRefusal(t, err, CodeRegistrationScanFailed)
}
