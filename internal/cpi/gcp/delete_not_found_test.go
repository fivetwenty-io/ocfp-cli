package gcp

import (
	"errors"
	"net/http"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"google.golang.org/api/googleapi"
)

// A 404 is a not-found whatever reason the API names with it.
func TestWrapGCPErrorTypesEvery404(t *testing.T) {
	answered := func(status int, reason string) error {
		return &googleapi.Error{Code: status, Errors: []googleapi.ErrorItem{{Reason: reason}}}
	}

	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"reason notFound": {err: answered(http.StatusNotFound, "notFound"), want: true},
		"another reason":  {err: answered(http.StatusNotFound, "resourceNotReady"), want: true},
		"a server error":  {err: answered(http.StatusInternalServerError, "backendError")},
		"404 in the text": {err: errors.New("proxy: 404 page not found")},
	} {
		if got := cpi.IsNotFound(WrapGCPError(tc.err, "delete")); got != tc.want {
			t.Errorf("%s: not found %v, want %v", name, got, tc.want)
		}
	}
}
