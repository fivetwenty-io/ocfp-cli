package azure

import (
	"errors"
	"net/http"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// Teardown trusts only a typed not-found, which every Azure delete gets from
// here.
func TestWrapAzureErrorTypesEvery404(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"404 with a code":    {err: &azcore.ResponseError{StatusCode: http.StatusNotFound, ErrorCode: "ResourceNotFound"}, want: true},
		"404 without a code": {err: &azcore.ResponseError{StatusCode: http.StatusNotFound}, want: true},
		"a server error":     {err: &azcore.ResponseError{StatusCode: http.StatusInternalServerError}},
		"404 in the text":    {err: errors.New("proxy: 404 page not found")},
	} {
		if got := cpi.IsNotFound(WrapAzureError(tc.err, "delete")); got != tc.want {
			t.Errorf("%s: not found %v, want %v", name, got, tc.want)
		}
	}
}
