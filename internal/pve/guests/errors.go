package guests

import (
	"errors"

	pveapierrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"

	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

// Code names why a read failed, for a program that reads it.
type Code string

// The codes of a failed read.
const (
	CodeConfigMissing    Code = "PVE_CONFIG_MISSING"
	CodeBlocUnreadable   Code = "PVE_BLOC_UNREADABLE"
	CodeAccessRefused    Code = "PVE_ACCESS_REFUSED"
	CodePrivilegeMissing Code = "PVE_PRIVILEGE_MISSING"
	CodeUnreachable      Code = "PVE_UNREACHABLE"
	CodeReadFailed       Code = "PVE_READ_FAILED"
	CodeAnswerUnreadable Code = "PVE_ANSWER_UNREADABLE"
)

var codeText = map[Code]string{
	CodeConfigMissing:    "the bloc's config does not say how to reach Proxmox VE",
	CodeBlocUnreadable:   "the bloc's deployments on this host cannot be read",
	CodeAccessRefused:    "Proxmox VE refused the bloc's token",
	CodePrivilegeMissing: "the bloc's token may not read the cluster's guests",
	CodeUnreachable:      "Proxmox VE did not answer",
	CodeReadFailed:       "Proxmox VE answered the read with an error",
	CodeAnswerUnreadable: "Proxmox VE gave an answer in a form that this command does not know",
}

// Error is a read that failed. Its text never repeats what the server said,
// and never holds any part of the token.
type Error struct{ Code Code }

// Error gives the code and what it means.
func (e *Error) Error() string { return string(e.Code) + ": " + codeText[e.Code] }

// coded is the failure that err, from a call to Proxmox VE, amounts to.
func coded(err error) *Error {
	var (
		auth *pveapierrors.AuthenticationError
		perm *pveapierrors.PermissionError
	)

	switch {
	case errors.As(err, &auth):
		return &Error{Code: CodeAccessRefused}
	case errors.As(err, &perm):
		return &Error{Code: CodePrivilegeMissing}
	}

	switch leftover.Describe(err) {
	case "timeout", "canceled", "connection error", "certificate could not be verified":
		return &Error{Code: CodeUnreachable}
	default:
		return &Error{Code: CodeReadFailed}
	}
}
