package vault

import (
	"errors"
	"maps"
	"strings"
	"testing"
)

// fakeSafe is a minimal SafeInterface stub backed by an in-memory map.
type fakeSafe struct {
	data       map[string]map[string]interface{}
	failOnRead error
}

func newFakeSafe() *fakeSafe {
	return &fakeSafe{data: map[string]map[string]interface{}{}}
}

func (f *fakeSafe) Set(path, key string, value interface{}) error {
	if _, ok := f.data[path]; !ok {
		f.data[path] = map[string]interface{}{}
	}

	f.data[path][key] = value

	return nil
}

func (f *fakeSafe) SetMultiple(path string, data map[string]interface{}) error {
	if _, ok := f.data[path]; !ok {
		f.data[path] = map[string]interface{}{}
	}

	for k, v := range data {
		f.data[path][k] = v
	}

	return nil
}

func (f *fakeSafe) Get(path, key string) (interface{}, error) {
	if d, ok := f.data[path]; ok {
		return d[key], nil
	}

	return nil, nil
}

func (f *fakeSafe) GetAll(path string) (map[string]interface{}, error) {
	if f.failOnRead != nil {
		return nil, f.failOnRead
	}

	if d, ok := f.data[path]; ok {
		return d, nil
	}

	return nil, ErrNoSecretFoundAtPath(path)
}

func (f *fakeSafe) Exists(path string) (bool, error) {
	_, ok := f.data[path]
	return ok, nil
}

func (f *fakeSafe) Delete(path, key string) error {
	if d, ok := f.data[path]; ok {
		delete(d, key)
	}

	return nil
}

func (f *fakeSafe) List(string) ([]string, error)                 { return nil, nil }
func (f *fakeSafe) Export(string) (map[string]interface{}, error) { return nil, nil }
func (f *fakeSafe) Import(string, map[string]interface{}) error   { return nil }
func (f *fakeSafe) GetEngineInfo(string) (*EngineInfo, error)     { return nil, nil }
func (f *fakeSafe) MustGet(path, key string) interface{}          { v, _ := f.Get(path, key); return v }
func (f *fakeSafe) GetString(path, key string) (string, error) {
	v, _ := f.Get(path, key)
	s, _ := v.(string)
	return s, nil
}
func (f *fakeSafe) GetJSON(string, string) ([]byte, error) { return nil, nil }

func TestLoadOrGenerateBlocCA_ColdPathGeneratesAndWrites(t *testing.T) {
	t.Parallel()

	safe := newFakeSafe()

	mat, err := LoadOrGenerateBlocCA(safe, "pve-wayne")
	if err != nil {
		t.Fatalf("LoadOrGenerateBlocCA: %v", err)
	}

	if mat.CertPEM == "" || mat.KeyPEM == "" || mat.Fingerprint == "" {
		t.Errorf("returned material is incomplete: %+v", mat)
	}

	stored, ok := safe.data["secret/ocfp/pve-wayne/ca"]
	if !ok {
		t.Fatalf("expected secret/ocfp/pve-wayne/ca to be written")
	}

	if stored["cert"] != mat.CertPEM || stored["key"] != mat.KeyPEM || stored["fingerprint"] != mat.Fingerprint {
		t.Errorf("stored values do not match returned material")
	}

	if _, ok := stored["created_at"]; !ok {
		t.Errorf("created_at missing from stored CA")
	}
}

func TestLoadOrGenerateBlocCA_WarmPathReturnsExisting(t *testing.T) {
	t.Parallel()

	safe := newFakeSafe()

	first, err := LoadOrGenerateBlocCA(safe, "pve-wayne")
	if err != nil {
		t.Fatalf("first call: %v", err)
	}

	second, err := LoadOrGenerateBlocCA(safe, "pve-wayne")
	if err != nil {
		t.Fatalf("second call: %v", err)
	}

	if first.Fingerprint != second.Fingerprint {
		t.Errorf("fingerprint changed on warm path: %q → %q", first.Fingerprint, second.Fingerprint)
	}

	if first.CertPEM != second.CertPEM {
		t.Errorf("cert PEM changed on warm path")
	}
}

// A CA that cannot be read may still be there, and every certificate of the
// bloc hangs from it, so no new one is made over it.
func TestLoadOrGenerateBlocCA_UnreadPathMintsNothing(t *testing.T) {
	t.Parallel()

	errSealed := errors.New("vault sealed")
	safe := newFakeSafe()
	safe.failOnRead = errSealed

	_, err := LoadOrGenerateBlocCA(safe, "pve-wayne")
	if !errors.Is(err, errSealed) {
		t.Fatalf("LoadOrGenerateBlocCA = %v, want the read's error", err)
	}

	if len(safe.data) != 0 {
		t.Errorf("wrote a CA over one that could not be read")
	}
}

// A vault says that a path holds nothing with ErrSecretNotFound.
func TestLoadOrGenerateBlocCA_MintsForAPathWithNoSecret(t *testing.T) {
	t.Parallel()

	safe := newFakeSafe()
	safe.failOnRead = ErrNoSecretFoundAtPath("secret/ocfp/pve-wayne/ca")

	_, err := LoadOrGenerateBlocCA(safe, "pve-wayne")
	if err != nil {
		t.Fatalf("LoadOrGenerateBlocCA: %v", err)
	}

	if _, ok := safe.data["secret/ocfp/pve-wayne/ca"]; !ok {
		t.Errorf("no CA was written")
	}
}

// A CA is rotated by deleting its secret, and KV v2 answers a read of a
// deleted secret with its metadata.
func TestLoadOrGenerateBlocCA_MintsAfterTheSecretWasDeleted(t *testing.T) {
	t.Parallel()

	const path = "secret/ocfp/pve-wayne/ca"

	safe := newFakeSafe()
	safe.data[path] = map[string]interface{}{"data": nil, "metadata": map[string]interface{}{"version": 2}}

	mat, err := LoadOrGenerateBlocCA(safe, "pve-wayne")
	if err != nil {
		t.Fatalf("LoadOrGenerateBlocCA: %v", err)
	}

	if mat.CertPEM == "" || safe.data[path]["cert"] != mat.CertPEM {
		t.Errorf("no new CA was written")
	}
}

// A secret that lacks the cert or the key is a damaged CA and not a missing
// one, so nothing is made over it, whatever it holds.
func TestLoadOrGenerateBlocCA_DamagedSecretMintsNothing(t *testing.T) {
	t.Parallel()

	const path = "secret/ocfp/pve-wayne/ca"

	for name, secret := range map[string]map[string]interface{}{
		"no key":          {"cert": "CERT-VALUE"},
		"no cert":         {"key": "KEY-VALUE"},
		"an empty key":    {"cert": "CERT-VALUE", "key": ""},
		"an empty cert":   {"cert": "", "key": "KEY-VALUE"},
		"a cert of a map": {"cert": map[string]interface{}{}, "key": "KEY-VALUE"},
		"another key":     {"fingerprint": "FP-VALUE"},
		"no keys":         {},
		"nil":             nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			safe := newFakeSafe()
			safe.data[path] = maps.Clone(secret)

			_, err := LoadOrGenerateBlocCA(safe, "pve-wayne")
			if !errors.Is(err, ErrBlocCAMalformed) {
				t.Fatalf("LoadOrGenerateBlocCA = %v, want ErrBlocCAMalformed", err)
			}

			if !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "-VALUE") {
				t.Errorf("the error %q must name the path and no value", err)
			}

			if len(safe.data[path]) != len(secret) {
				t.Errorf("the secret was written over")
			}
		})
	}
}

func TestLoadBlocCA_TableDriven(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		setup      func() *fakeSafe
		blocName   string
		wantErrIs  error
		wantCert   string
		wantKey    string
		wantFPrint string
	}{
		{
			name: "found returns persisted material",
			setup: func() *fakeSafe {
				safe := newFakeSafe()
				safe.data["secret/ocfp/pve-wayne/ca"] = map[string]interface{}{
					"cert":        "CERT-PEM",
					"key":         "KEY-PEM",
					"fingerprint": "abc123",
					"created_at":  "2026-01-01T00:00:00Z",
				}

				return safe
			},
			blocName:   "pve-wayne",
			wantCert:   "CERT-PEM",
			wantKey:    "KEY-PEM",
			wantFPrint: "abc123",
		},
		{
			name:      "not found when path absent",
			setup:     newFakeSafe,
			blocName:  "pve-wayne",
			wantErrIs: ErrBlocCANotFound,
		},
		{
			name: "not found when the vault says so",
			setup: func() *fakeSafe {
				safe := newFakeSafe()
				safe.failOnRead = ErrNoSecretFoundAtPath("secret/ocfp/pve-wayne/ca")

				return safe
			},
			blocName:  "pve-wayne",
			wantErrIs: ErrBlocCANotFound,
		},
		{
			name: "unread when backing safe read errors",
			setup: func() *fakeSafe {
				safe := newFakeSafe()
				safe.failOnRead = ErrMountsDenied

				return safe
			},
			blocName:  "pve-wayne",
			wantErrIs: ErrMountsDenied,
		},
		{
			name: "malformed cert missing cert field",
			setup: func() *fakeSafe {
				safe := newFakeSafe()
				safe.data["secret/ocfp/pve-wayne/ca"] = map[string]interface{}{
					"cert": "",
					"key":  "KEY-PEM",
				}

				return safe
			},
			blocName:  "pve-wayne",
			wantErrIs: ErrBlocCAMalformed,
		},
		{
			name: "malformed cert missing key field",
			setup: func() *fakeSafe {
				safe := newFakeSafe()
				safe.data["secret/ocfp/pve-wayne/ca"] = map[string]interface{}{
					"cert": "CERT-PEM",
					"key":  "",
				}

				return safe
			},
			blocName:  "pve-wayne",
			wantErrIs: ErrBlocCAMalformed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mat, err := LoadBlocCA(tt.setup(), tt.blocName)

			if tt.wantErrIs != nil {
				if !errors.Is(err, tt.wantErrIs) {
					t.Fatalf("expected error wrapping %v, got %v", tt.wantErrIs, err)
				}

				return
			}

			if err != nil {
				t.Fatalf("LoadBlocCA: unexpected error: %v", err)
			}

			if mat.CertPEM != tt.wantCert || mat.KeyPEM != tt.wantKey || mat.Fingerprint != tt.wantFPrint {
				t.Errorf("LoadBlocCA returned %+v, want cert=%q key=%q fingerprint=%q",
					mat, tt.wantCert, tt.wantKey, tt.wantFPrint)
			}
		})
	}
}

// The advice for a CA that was not found is to make one, so a failed read
// must not look like that.
func TestLoadBlocCA_UnreadIsNotNotFound(t *testing.T) {
	t.Parallel()

	safe := newFakeSafe()
	safe.failOnRead = ErrMountsDenied

	_, err := LoadBlocCA(safe, "pve-wayne")
	if err == nil || errors.Is(err, ErrBlocCANotFound) {
		t.Fatalf("LoadBlocCA = %v, want the read's error", err)
	}
}

func TestLoadBlocCA_RequiresInputs(t *testing.T) {
	t.Parallel()

	_, err := LoadBlocCA(nil, "pve-wayne")
	if err == nil {
		t.Errorf("expected error for nil safe")
	}

	_, err = LoadBlocCA(newFakeSafe(), "")
	if err == nil {
		t.Errorf("expected error for empty bloc")
	}
}

// LoadBlocCA never mints — this is the defining contract difference from
// LoadOrGenerateBlocCA. Assert the safe is never written to on the
// not-found path.
func TestLoadBlocCA_NeverMints(t *testing.T) {
	t.Parallel()

	safe := newFakeSafe()

	_, err := LoadBlocCA(safe, "pve-wayne")
	if !errors.Is(err, ErrBlocCANotFound) {
		t.Fatalf("expected ErrBlocCANotFound, got %v", err)
	}

	if _, ok := safe.data["secret/ocfp/pve-wayne/ca"]; ok {
		t.Errorf("LoadBlocCA must never write to the safe, but a secret was persisted")
	}
}

func TestLoadOrGenerateBlocCA_RequiresInputs(t *testing.T) {
	t.Parallel()

	_, err := LoadOrGenerateBlocCA(nil, "pve-wayne")
	if err == nil {
		t.Errorf("expected error for nil safe")
	}

	_, err = LoadOrGenerateBlocCA(newFakeSafe(), "")
	if err == nil {
		t.Errorf("expected error for empty bloc")
	}
}
