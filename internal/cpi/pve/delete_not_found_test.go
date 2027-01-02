package pve

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	pveapierrors "github.com/fivetwenty-io/proxmox-apiclient-go/v3/pkg/errors"
)

// failingDeletePVE answers every DELETE with err.
type failingDeletePVE struct {
	*fakePVEClient

	err error
}

func (f failingDeletePVE) DeleteCtx(context.Context, string, map[string]interface{}) (interface{}, error) {
	return nil, f.err
}

// Teardown trusts only a typed not-found, so a delete has to type Proxmox's own
// 404. A server error that names VM 40412 isn't one.
func TestDeletesTypeProxmoxsOwnNotFound(t *testing.T) {
	deletes := map[string]func(context.Context, *Client) error{
		"volume": func(ctx context.Context, c *Client) error {
			return (&StorageManager{client: c}).DeleteVolume(ctx, "vmdata:vm-40412-disk-0")
		},
		"snapshot": func(ctx context.Context, c *Client) error {
			return (&StorageManager{client: c}).DeleteSnapshot(ctx, "40412:before")
		},
		"SDN network": func(ctx context.Context, c *Client) error {
			return (&NetworkManager{client: c}).DeleteNetwork(ctx, "vnet1")
		},
		"security group": func(ctx context.Context, c *Client) error {
			return (&SecurityManager{client: c}).DeleteSecurityGroup(ctx, "bloc")
		},
	}

	for name, remove := range deletes {
		t.Run(name, func(t *testing.T) {
			client := func(status int) *Client {
				fake := &fakePVEClient{getResponses: map[string]interface{}{
					"/cluster/firewall/groups/bloc":         []interface{}{},
					"/nodes/pve1/qemu/40412/status/current": map[string]interface{}{"status": "stopped"},
				}}

				return &Client{
					config: &Config{Node: "pve1", NetworkMode: networkModeSDN},
					pveClient: failingDeletePVE{
						fakePVEClient: fake,
						err:           &pveapierrors.APIError{HTTPCode: status, Message: "vm-40412"},
					},
				}
			}

			// The client itself reads a volume's 404 as deleted, and either
			// answer lets teardown count the resource as gone.
			if err := remove(context.Background(), client(http.StatusNotFound)); err != nil && !cpi.IsNotFound(err) {
				t.Errorf("a 404: %v, want a success or a not-found", err)
			}

			err := remove(context.Background(), client(http.StatusInternalServerError))
			if err == nil || cpi.IsNotFound(err) {
				t.Errorf("a server error: %v, want a failure that isn't a not-found", err)
			}
		})
	}
}

// An external blobstore that says a bucket is gone says it with a 404.
func TestBucketDeletesTypeTheObjectStoresNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<Error><Code>NoSuchBucket</Code><Message>gone</Message></Error>`))
	}))
	t.Cleanup(srv.Close)

	manager := &StorageManager{client: &Client{config: &Config{
		BlobstoreMode:      "external",
		BlobstoreEndpoint:  srv.URL,
		BlobstoreRegion:    "us-east-1",
		BlobstoreAccessKey: "AKIA-TEST",
		BlobstoreSecretKey: "secret-test",
		BlobstorePathStyle: true,
	}}}

	for name, remove := range map[string]func(context.Context, string) error{
		"delete": manager.DeleteBucket,
		"empty":  manager.EmptyBucket,
	} {
		if err := remove(context.Background(), "bloc-bosh"); !cpi.IsNotFound(err) {
			t.Errorf("%s: %v, want a not-found", name, err)
		}
	}
}
