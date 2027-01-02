package stackit

import (
	"errors"
	"net/http"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/stackitcloud/stackit-sdk-go/core/oapierror"
)

// typeNotFound types the API's own 404 as cpi's not-found, which teardown
// trusts. Every other error is returned as it is.
func typeNotFound(err error) error {
	var apiErr *oapierror.GenericOpenAPIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		return err
	}

	return &cpi.ProviderError{Provider: "stackit", Code: "NotFound", Message: err.Error()}
}
