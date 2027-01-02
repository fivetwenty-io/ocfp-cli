package stackit

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/stackitcloud/stackit-sdk-go/core/oapierror"
	iaas "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2api"
	lb "github.com/stackitcloud/stackit-sdk-go/services/loadbalancer/v2api"
	objectstorage "github.com/stackitcloud/stackit-sdk-go/services/objectstorage/v2api"
)

// deleteClient is a client whose every delete, and the read of a bucket, fails
// with err.
func deleteClient(err error) *Client {
	var (
		network  = func(iaas.ApiDeleteNetworkRequest) error { return err }
		address  = func(iaas.ApiDeletePublicIPRequest) error { return err }
		nic      = func(iaas.ApiDeleteNicRequest) error { return err }
		group    = func(iaas.ApiDeleteSecurityGroupRequest) error { return err }
		server   = func(iaas.ApiDeleteServerRequest) error { return err }
		volume   = func(iaas.ApiDeleteVolumeRequest) error { return err }
		snapshot = func(iaas.ApiDeleteSnapshotRequest) error { return err }
		keypair  = func(iaas.ApiDeleteKeyPairRequest) error { return err }
		balancer = func(lb.ApiDeleteLoadBalancerRequest) (map[string]interface{}, error) { return nil, err }
		bucket   = func(objectstorage.ApiDeleteBucketRequest) (*objectstorage.DeleteBucketResponse, error) {
			return nil, err
		}
		read = func(objectstorage.ApiGetBucketRequest) (*objectstorage.GetBucketResponse, error) { return nil, err }
		cred = func(objectstorage.ApiDeleteCredentialsGroupRequest) (*objectstorage.DeleteCredentialsGroupResponse, error) {
			return nil, err
		}
		networks = func(iaas.ApiListNetworksRequest) (*iaas.NetworkListResponse, error) {
			return &iaas.NetworkListResponse{Items: []iaas.Network{{Id: "net-1"}}}, nil
		}
		nics = func(iaas.ApiListNicsRequest) (*iaas.NICListResponse, error) {
			id := "nic-1"

			return &iaas.NICListResponse{Items: []iaas.NIC{{Id: &id}}}, nil
		}
		serverNICs = func(iaas.ApiListServerNICsRequest) (*iaas.NICListResponse, error) {
			return &iaas.NICListResponse{}, nil
		}
	)

	return &Client{
		config: &Config{ProjectID: "proj", Region: "eu01"},
		iaasClient: &iaas.APIClient{DefaultAPI: &iaas.DefaultAPIServiceMock{
			DeleteNetworkExecuteMock:       &network,
			DeletePublicIPExecuteMock:      &address,
			DeleteNicExecuteMock:           &nic,
			DeleteSecurityGroupExecuteMock: &group,
			DeleteServerExecuteMock:        &server,
			DeleteVolumeExecuteMock:        &volume,
			DeleteSnapshotExecuteMock:      &snapshot,
			DeleteKeyPairExecuteMock:       &keypair,
			ListNetworksExecuteMock:        &networks,
			ListNicsExecuteMock:            &nics,
			ListServerNICsExecuteMock:      &serverNICs,
		}},
		lbClient: &lb.APIClient{DefaultAPI: &lb.DefaultAPIServiceMock{
			DeleteLoadBalancerExecuteMock: &balancer,
		}},
		objClient: &objectstorage.APIClient{DefaultAPI: &objectstorage.DefaultAPIServiceMock{
			DeleteBucketExecuteMock:           &bucket,
			GetBucketExecuteMock:              &read,
			DeleteCredentialsGroupExecuteMock: &cred,
		}},
	}
}

// Teardown trusts only a typed not-found, so every delete has to type the API's
// own 404, and nothing else.
func TestDeletesTypeTheAPIsOwnNotFound(t *testing.T) {
	deletes := map[string]func(context.Context, *Client) error{
		"network": func(ctx context.Context, c *Client) error {
			return (&NetworkManager{client: c}).DeleteNetwork(ctx, "id")
		},
		"floating IP": func(ctx context.Context, c *Client) error {
			return (&NetworkManager{client: c}).ReleaseFloatingIP(ctx, "id")
		},
		"public IP": func(ctx context.Context, c *Client) error {
			return (&NetworkManager{client: c}).DeletePublicIP(ctx, "id")
		},
		"network interface": func(ctx context.Context, c *Client) error {
			return (&NetworkManager{client: c}).DeleteNetworkInterface(ctx, "nic-1")
		},
		"security group": func(ctx context.Context, c *Client) error {
			return (&SecurityManager{client: c}).DeleteSecurityGroup(ctx, "id")
		},
		"load balancer": func(ctx context.Context, c *Client) error {
			return (&LoadBalancerManager{client: c}).DeleteLoadBalancer(ctx, "id")
		},
		"server": func(ctx context.Context, c *Client) error {
			return (&ComputeManager{client: c}).DeleteInstance(ctx, "id")
		},
		"key pair": func(ctx context.Context, c *Client) error {
			return (&ComputeManager{client: c}).DeleteKeyPair(ctx, "id")
		},
		"volume": func(ctx context.Context, c *Client) error {
			return (&StorageManager{client: c}).DeleteVolume(ctx, "id")
		},
		"snapshot": func(ctx context.Context, c *Client) error {
			return (&StorageManager{client: c}).DeleteSnapshot(ctx, "id")
		},
		"bucket": func(ctx context.Context, c *Client) error {
			return (&StorageManager{client: c}).DeleteBucket(ctx, "id")
		},
		"bucket emptying": func(ctx context.Context, c *Client) error {
			return (&StorageManager{client: c}).EmptyBucket(ctx, "id")
		},
		"credentials group": func(ctx context.Context, c *Client) error {
			return (&StorageManager{client: c}).DeleteCredentialsGroup(ctx, "id")
		},
	}

	for name, remove := range deletes {
		t.Run(name, func(t *testing.T) {
			err := remove(context.Background(), deleteClient(&oapierror.GenericOpenAPIError{StatusCode: http.StatusNotFound}))
			if !cpi.IsNotFound(err) {
				t.Errorf("a 404: %v, want a not-found", err)
			}

			for _, other := range []error{
				&oapierror.GenericOpenAPIError{StatusCode: http.StatusInternalServerError},
				errors.New("proxy: 404 page not found"),
			} {
				err = remove(context.Background(), deleteClient(other))
				if err == nil || cpi.IsNotFound(err) {
					t.Errorf("%v: got %v, want a failure that isn't a not-found", other, err)
				}
			}
		})
	}
}
