package stackit

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stackitcloud/stackit-sdk-go/core/oapierror"
	iaas "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2api"
)

func nicListManager(nicsErr error) *NetworkManager {
	networkID := "net-1"
	listNetworks := func(iaas.ApiListNetworksRequest) (*iaas.NetworkListResponse, error) {
		return &iaas.NetworkListResponse{Items: []iaas.Network{{Id: networkID}}}, nil
	}
	listNICs := func(iaas.ApiListNicsRequest) (*iaas.NICListResponse, error) {
		return nil, nicsErr
	}

	return &NetworkManager{client: &Client{
		config: &Config{ProjectID: "proj", Region: "eu01"},
		iaasClient: &iaas.APIClient{DefaultAPI: &iaas.DefaultAPIServiceMock{
			ListNetworksExecuteMock: &listNetworks,
			ListNicsExecuteMock:     &listNICs,
		}},
	}}
}

// Teardown is the only caller, and a network interface it doesn't know about
// blocks the deletion of its network.
func TestListNetworkInterfaces_FailsWhenANetworkCannotBeRead(t *testing.T) {
	_, err := nicListManager(errors.New("refused")).ListNetworkInterfaces(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "net-1") {
		t.Fatalf("ListNetworkInterfaces error = %v, want one that names net-1", err)
	}
}

func TestListNetworkInterfaces_SkipsANetworkThatIsGone(t *testing.T) {
	nics, err := nicListManager(&oapierror.GenericOpenAPIError{StatusCode: 404}).ListNetworkInterfaces(context.Background(), nil)
	if err != nil || len(nics) != 0 {
		t.Fatalf("ListNetworkInterfaces = %v, %v, want nothing and no error", nics, err)
	}
}
