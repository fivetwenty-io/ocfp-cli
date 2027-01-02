package stackit

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/stackitcloud/stackit-sdk-go/core/oapierror"
	iaas "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2api"
)

// Only the API's own 404 says that a volume doesn't exist.
func TestGetVolume_NotFoundComesFromTheStatusCode(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"404 status":  {err: &oapierror.GenericOpenAPIError{StatusCode: http.StatusNotFound}, want: true},
		"500 status":  {err: &oapierror.GenericOpenAPIError{StatusCode: http.StatusInternalServerError}},
		"404 in text": {err: errors.New("proxy: 404 page not found")},
	} {
		get := func(iaas.ApiGetVolumeRequest) (*iaas.Volume, error) { return nil, tc.err }
		manager := &StorageManager{client: &Client{
			config:     &Config{ProjectID: "project"},
			iaasClient: &iaas.APIClient{DefaultAPI: &iaas.DefaultAPIServiceMock{GetVolumeExecuteMock: &get}},
		}}

		_, err := manager.GetVolume(context.Background(), "volume")
		if err == nil || cpi.IsNotFound(err) != tc.want {
			t.Errorf("%s: GetVolume error %v, want not found %v", name, err, tc.want)
		}
	}
}
