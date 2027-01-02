package stackit

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	iaas "github.com/stackitcloud/stackit-sdk-go/services/iaas/v2api"
)

// createCalls is what a fake STACKIT was asked to make or remove.
type createCalls struct {
	servers, nicsRemoved int
}

// newCreateManager fakes a STACKIT that makes server srv-1 and can't be read
// after that. nicErr, serverErr, and removeErr refuse the one call each. With
// no nicErr, STACKIT makes a NIC and doesn't say its ID.
func newCreateManager(nicErr, serverErr, readErr error, removeErr ...error) (*ComputeManager, *createCalls) {
	calls := &createCalls{}
	serverID, name := "srv-1", "prod-artifacts"

	createNIC := func(iaas.ApiCreateNicRequest) (*iaas.NIC, error) {
		if nicErr != nil {
			return nil, nicErr
		}

		return &iaas.NIC{}, nil
	}
	deleteNIC := func(iaas.ApiDeleteNicRequest) error {
		calls.nicsRemoved++

		return errors.Join(removeErr...)
	}
	createServer := func(iaas.ApiCreateServerRequest) (*iaas.Server, error) {
		if serverErr != nil {
			return nil, serverErr
		}

		calls.servers++

		return &iaas.Server{Id: &serverID, Name: name}, nil
	}
	getServer := func(iaas.ApiGetServerRequest) (*iaas.Server, error) { return nil, readErr }

	return &ComputeManager{client: &Client{
		config: &Config{ProjectID: "proj", Region: "eu01"},
		iaasClient: &iaas.APIClient{DefaultAPI: &iaas.DefaultAPIServiceMock{
			CreateNicExecuteMock:    &createNIC,
			DeleteNicExecuteMock:    &deleteNIC,
			CreateServerExecuteMock: &createServer,
			GetServerExecuteMock:    &getServer,
		}},
	}}, calls
}

// The server exists, so the caller has to learn its ID to record it. Without
// that a later run makes a second one.
func TestCreateInstanceNamesAServerThatDoesNotBecomeActive(t *testing.T) {
	t.Parallel()

	unread := errors.New("the server can't be read")
	req := &cpi.InstanceRequest{Name: "prod-artifacts", NetworkID: "net-1"}

	for name, create := range map[string]func(*ComputeManager) (*cpi.Instance, error){
		"with DHCP": func(m *ComputeManager) (*cpi.Instance, error) { return m.CreateInstance(context.Background(), req) },
		"with a static NIC": func(m *ComputeManager) (*cpi.Instance, error) {
			return m.createServerWithNIC(context.Background(), req, "nic-1")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager, calls := newCreateManager(nil, nil, unread)

			inst, err := create(manager)
			if !errors.Is(err, unread) {
				t.Fatalf("error = %v, want the failed read", err)
			}

			if inst == nil || inst.ID != "srv-1" {
				t.Errorf("instance = %v, want srv-1", inst)
			}

			if calls.nicsRemoved != 0 {
				t.Error("the NIC of a server that exists was removed")
			}
		})
	}
}

func TestCreateInstanceGivesNoInstanceWhenNoneWasMade(t *testing.T) {
	t.Parallel()

	refused := errors.New("no room for a server")
	manager, calls := newCreateManager(nil, refused, nil)

	inst, err := manager.createServerWithNIC(context.Background(), &cpi.InstanceRequest{Name: "prod-artifacts", NetworkID: "net-1"}, "nic-1")
	if inst != nil || !errors.Is(err, refused) {
		t.Errorf("instance %v, error %v, want the refusal alone", inst, err)
	}

	if calls.nicsRemoved != 1 {
		t.Errorf("removed %d NICs, want the one made for the server", calls.nicsRemoved)
	}
}

// A NIC that stays behind holds the address, and the next run can't make one
// with it. Someone has to find it, and the error is the only place that says so.
func TestCreateInstanceNamesANICThatStaysBehind(t *testing.T) {
	t.Parallel()

	req := &cpi.InstanceRequest{Name: "prod-artifacts", NetworkID: "net-1", StaticPrivateIP: "10.0.0.9", StaticPrivateIPRequired: true}

	t.Run("when it can't be removed", func(t *testing.T) {
		t.Parallel()

		refused, kept := errors.New("no room for a server"), errors.New("the NIC can't be removed")
		manager, _ := newCreateManager(nil, refused, nil, kept)

		inst, err := manager.createServerWithNIC(context.Background(), req, "nic-1")
		if inst != nil || !errors.Is(err, refused) || !errors.Is(err, kept) {
			t.Fatalf("instance %v, error %v, want both refusals", inst, err)
		}

		namesAll(t, err, "nic-1", "net-1", "10.0.0.9")
	})

	t.Run("when STACKIT doesn't say its ID", func(t *testing.T) {
		t.Parallel()

		manager, calls := newCreateManager(nil, nil, errors.New("the server can't be read"))

		_, err := manager.CreateInstance(context.Background(), req)
		if !errors.Is(err, ErrNICCreatedButNoID) {
			t.Fatalf("error = %v, want %v", err, ErrNICCreatedButNoID)
		}

		namesAll(t, err, "prod-artifacts", "net-1", "10.0.0.9")

		if calls.servers != 0 {
			t.Error("a server was made")
		}
	})
}

func namesAll(t *testing.T, err error, parts ...string) {
	t.Helper()

	for _, part := range parts {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("the error %q doesn't name %s", err, part)
		}
	}
}

// Clients reach the artifacts VM only at the address in its certificate. A
// bastion goes on with the address that DHCP gives it.
func TestCreateInstanceTakesAnotherAddressOnlyWhereThatIsAllowed(t *testing.T) {
	t.Parallel()

	taken := errors.New("the address is in use")
	unread := errors.New("the server can't be read")

	for name, tc := range map[string]struct {
		required bool
		want     error
		servers  int
	}{
		"required": {required: true, want: taken},
		"wished":   {want: unread, servers: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manager, calls := newCreateManager(taken, nil, unread)

			_, err := manager.CreateInstance(context.Background(), &cpi.InstanceRequest{
				Name: "prod-artifacts", NetworkID: "net-1", StaticPrivateIP: "10.0.0.9", StaticPrivateIPRequired: tc.required,
			})
			if !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want %v", err, tc.want)
			}

			if calls.servers != tc.servers {
				t.Errorf("made %d servers, want %d", calls.servers, tc.servers)
			}
		})
	}
}
