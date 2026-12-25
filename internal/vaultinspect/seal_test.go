package vaultinspect

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/vault/api"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

func TestSealNamesTheVaultAndItsKit(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	kit := func(string) (string, error) { return "openbao", nil }
	unknown := func(string) (string, error) { return "", errors.New("no config") }
	mgmt := vault.SealStatus{Initialized: true, Sealed: true, Shamir: true, Shares: 5, Threshold: 3, Progress: 1}
	inception, itself := mgmt, mgmt
	inception.Inception, itself.Shamir = true, false

	cases := []struct {
		name   string
		status vault.SealStatus
		kit    func(string) (string, error)
		want   SealReport
	}{
		{"management", mgmt, kit, SealReport{Vault: VaultManagement, Env: "lab-mgmt", Kit: "openbao", SealType: SealShamir}},
		{"management that opens itself", itself, kit, SealReport{Vault: VaultManagement, Env: "lab-mgmt", Kit: "openbao", SealType: SealAuto}},
		{"management without its config", mgmt, unknown, SealReport{Vault: VaultManagement, Env: "lab-mgmt", SealType: SealShamir}},
		{"inception", inception, kit, SealReport{Vault: VaultInception, SealType: SealShamir}},
	}

	for _, tc := range cases {
		want := tc.want
		want.ReadAt, want.Bloc, want.Initialized, want.Sealed = "2026-12-24T00:00:00Z", "lab", true, true
		want.Shares, want.Threshold, want.Progress = 5, 3, 1

		got, err := Seal(context.Background(), "lab", now, func(context.Context, string) (vault.SealStatus, error) {
			return tc.status, nil
		}, tc.kit)
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", tc.name, got, err, want)
		}
	}
}

func TestSealFailuresAreCoded(t *testing.T) {
	t.Parallel()

	for want, under := range map[Code]error{
		CodeAccessMissing: vault.ErrNoBlocForVaultTarget,
		CodeUnreachable:   fmt.Errorf("read: %w", context.DeadlineExceeded),
		CodeReadFailed:    vault.ErrNoSealStatus,
		CodeDenied:        &api.ResponseError{StatusCode: 403, Errors: []string{sentinel}},
	} {
		_, err := Seal(context.Background(), "lab", time.Time{}, func(context.Context, string) (vault.SealStatus, error) {
			return vault.SealStatus{}, under
		}, nil)

		var e *Error
		if !errors.As(err, &e) || e.Code != want || e.Error() != string(want) {
			t.Errorf("%v: got %v, want the code %s alone", want, err, want)
		}
	}
}
