package vault

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sealVault serves body as the seal status of a vault, and fails the test
// for any other request and for one that carries a token.
func sealVault(t *testing.T, body string) string {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/sys/seal-status" || r.Header.Get("X-Vault-Token") != "" {
			t.Errorf("the vault was asked %s %s, with a token: %t", r.Method, r.URL.Path, r.Header.Get("X-Vault-Token") != "")
		}

		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	return srv.URL
}

// sealTargets saves the safe targets of the bloc lab in a home of its own.
func sealTargets(t *testing.T, inception, mgmt string) {
	t.Helper()
	clearVaultEnv(t)
	t.Setenv("VAULT_TOKEN", "")

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("OCFP_HOME", t.TempDir())

	body := "version: 1\ncurrent: other\nvaults:\n  other: {url: 'http://127.0.0.1:1', token: other-token}\n"
	for name, addr := range map[string]string{"lab" + InceptionTargetSuffix: inception, "lab" + MgmtTargetSuffix: mgmt} {
		if addr != "" {
			body += "  " + name + ": {url: '" + addr + "', token: seal-fixture-token}\n"
		}
	}

	if err := os.WriteFile(filepath.Join(home, ".saferc"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const sealedBody = `{"type":"shamir","initialized":true,"sealed":true,"t":3,"n":5,"progress":1,"nonce":"n"}`

func TestBlocSealStatusSaysWhichVaultItRead(t *testing.T) {
	addr := sealVault(t, sealedBody)
	want := SealStatus{Initialized: true, Sealed: true, Shamir: true, Shares: 5, Threshold: 3, Progress: 1}

	sealTargets(t, "", addr)

	if got, err := BlocSealStatus(context.Background(), "lab"); err != nil || got != want {
		t.Errorf("the management vault: %+v, %v; want %+v", got, err, want)
	}

	want.Inception = true

	sealTargets(t, addr, "")

	if got, err := BlocSealStatus(context.Background(), "lab"); err != nil || got != want {
		t.Errorf("the inception vault: %+v, %v; want %+v", got, err, want)
	}
}

// An address and token pinned in the environment are used as they are, and
// the token still stays out of the request.
func TestBlocSealStatusOfAPinnedVault(t *testing.T) {
	addr := sealVault(t, sealedBody)

	sealTargets(t, "", addr)
	t.Setenv("VAULT_ADDR", addr)
	t.Setenv("VAULT_TOKEN", "seal-pinned-token")

	if got, err := BlocSealStatus(context.Background(), "lab"); err != nil || got.Inception || !got.Sealed {
		t.Errorf("a pinned management vault: %+v, %v", got, err)
	}

	sealTargets(t, "", "")
	t.Setenv("VAULT_ADDR", addr)
	t.Setenv("VAULT_TOKEN", "seal-pinned-token")

	if got, err := BlocSealStatus(context.Background(), "lab"); err != nil || !got.Inception {
		t.Errorf("a pinned vault on this host that no target names: %+v, %v", got, err)
	}
}

// A vault whose seal is of any other type opens itself, and its shares are
// recovery shares, which open nothing.
func TestBlocSealStatusOfAVaultThatOpensItself(t *testing.T) {
	for _, kind := range []string{"static", "transit", "a type of tomorrow"} {
		sealTargets(t, "", sealVault(t, `{"type":"`+kind+`","recovery_seal":true,"initialized":true,"sealed":true,"t":3,"n":5}`))

		if got, err := BlocSealStatus(context.Background(), "lab"); err != nil || got.Shamir || !got.Sealed {
			t.Errorf("a %s seal: %+v, %v", kind, got, err)
		}
	}
}

func TestBlocSealStatusFailures(t *testing.T) {
	sealTargets(t, "", "")

	if _, err := BlocSealStatus(context.Background(), "lab"); !errors.Is(err, ErrNoBlocForVaultTarget) {
		t.Errorf("a bloc with no target: %v", err)
	}

	sealTargets(t, "", sealVault(t, `{"status":"ok"}`))

	if _, err := BlocSealStatus(context.Background(), "lab"); !errors.Is(err, ErrNoSealStatus) {
		t.Errorf("a server that is not a vault: %v", err)
	}

	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))

	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(hang) })
	sealTargets(t, "", srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := BlocSealStatus(ctx, "lab")
	if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "seal-fixture-token") {
		t.Errorf("a vault that never answers: %v", err)
	}
}
