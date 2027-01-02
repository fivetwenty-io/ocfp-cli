package stackit

import (
	"context"
	"testing"

	iaas "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The listing reads each address's labels and applies the filter itself,
// because the API has none.
func TestListFloatingIPsAppliesTheFilterToTheLabels(t *testing.T) {
	t.Parallel()

	address := func(id string, labels map[string]interface{}) iaas.PublicIp {
		return iaas.PublicIp{Id: &id, Labels: labels}
	}
	list := func(iaas.ApiListPublicIPsRequest) (*iaas.PublicIpListResponse, error) {
		return &iaas.PublicIpListResponse{Items: []iaas.PublicIp{
			address("own", map[string]interface{}{"bloc": "this-lab", "managed-by": "ocfp"}),
			address("other", map[string]interface{}{"bloc": "other-lab", "managed-by": "ocfp"}),
			address("hand-made", map[string]interface{}{"bloc": "this-lab"}),
			address("bare", nil),
		}}, nil
	}
	manager := &NetworkManager{client: &Client{
		config:     &Config{ProjectID: "proj", Region: "eu01"},
		iaasClient: &iaas.APIClient{DefaultAPI: &iaas.DefaultAPIServiceMock{ListPublicIPsExecuteMock: &list}},
	}}

	got, err := manager.ListFloatingIPs(context.Background(), map[string]string{"bloc": "this-lab", "managed-by": "ocfp"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "own", got[0].ID)
	assert.Equal(t, map[string]string{"bloc": "this-lab", "managed-by": "ocfp"}, got[0].Tags)

	all, err := manager.ListFloatingIPs(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, all, 4)
	assert.Equal(t, "other-lab", all[1].Tags["bloc"])
}
