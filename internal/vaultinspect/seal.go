package vaultinspect

import (
	"context"
	"errors"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// The vaults that hold a bloc's secrets: the one it starts with on the
// bastion, and the one its management environment deploys.
const (
	VaultInception  = "inception"
	VaultManagement = "management"
)

// The types of seal. A shamir seal opens with key shares that a caller
// gives, and an auto seal opens itself with a key it gets from elsewhere.
const (
	SealShamir = "shamir"
	SealAuto   = "auto"
)

// SealReport is the seal of the vault that holds a bloc's secrets, and which
// vault that is. Bloc is the bloc's name as ocfp takes it.
// Env and Kit are the Genesis environment and the kit of the management
// vault. Both are empty for the inception vault, and Kit is empty too when
// the bloc's config can't be read.
//
// A management vault can have several nodes, each with its own seal, and
// this is the seal of the one node that the bloc's vault address reaches.
type SealReport struct {
	ReadAt      string `json:"readAt"`
	Bloc        string `json:"bloc"`
	Vault       string `json:"vault"`
	Env         string `json:"env"`
	Kit         string `json:"kit"`
	SealType    string `json:"sealType"`
	Initialized bool   `json:"initialized"`
	Sealed      bool   `json:"sealed"`
	Shares      int    `json:"shares"`
	Threshold   int    `json:"threshold"`
	Progress    int    `json:"progress"`
}

// Seal reports the seal of the bloc's vault as status reads it. kit gives
// the name of the kit that deploys the management vault, and it is asked
// only for that vault.
func Seal(ctx context.Context, bloc string, now time.Time,
	status func(ctx context.Context, bloc string) (vault.SealStatus, error), kit func(bloc string) (string, error),
) (SealReport, error) {
	s, err := status(ctx, bloc)

	switch {
	case errors.Is(err, vault.ErrNoBlocForVaultTarget):
		return SealReport{}, &Error{Code: CodeAccessMissing}
	case errors.Is(err, context.DeadlineExceeded):
		return SealReport{}, &Error{Code: CodeUnreachable}
	case err != nil:
		return SealReport{}, readError("", err)
	}

	report := SealReport{
		ReadAt: now.UTC().Format(time.RFC3339), Bloc: bloc, Vault: VaultInception, SealType: SealAuto,
		Initialized: s.Initialized, Sealed: s.Sealed,
		Shares: s.Shares, Threshold: s.Threshold, Progress: s.Progress,
	}
	if s.Shamir {
		report.SealType = SealShamir
	}

	if s.Inception {
		return report, nil
	}

	report.Vault, report.Env = VaultManagement, planes(bloc)[0]

	if name, err := kit(bloc); err == nil {
		report.Kit = name
	}

	return report, nil
}
