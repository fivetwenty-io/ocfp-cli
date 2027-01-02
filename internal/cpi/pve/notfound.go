package pve

import (
	"errors"
	"net/http"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	pveapierrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
)

// typeNotFound types a 404, from Proxmox or from the object store, as cpi's
// not-found, which teardown trusts. Every other error is returned as it is.
// It isn't for guests: Proxmox answers for a missing one with a server error,
// and only the cluster's own list can say that a guest is gone.
func typeNotFound(err error) error {
	if !answeredNotFound(err) {
		return err
	}

	return &cpi.ProviderError{Provider: "pve", Code: "NotFound", Message: err.Error()}
}

func answeredNotFound(err error) bool {
	var answer interface{ HTTPStatusCode() int }
	if errors.As(err, &answer) {
		return answer.HTTPStatusCode() == http.StatusNotFound
	}

	var apiErr *pveapierrors.APIError
	if errors.As(err, &apiErr) {
		return apiErr.HTTPCode == http.StatusNotFound
	}

	return errors.Is(err, pveapierrors.ErrNotFound)
}
