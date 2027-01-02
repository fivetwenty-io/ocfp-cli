package gcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	compute "cloud.google.com/go/compute/apiv1"
	"google.golang.org/api/option"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// Bootstrap asks for a complete listing through this interface, and takes the
// plain one from a provider that doesn't have it.
var _ interface {
	ListEveryInstanceAndOffline(ctx context.Context, filters map[string]string) ([]*cpi.Instance, []string, error)
} = (*ComputeManager)(nil)

const emptyZone = `"zones/r-c":{"warning":{"code":"NO_RESULTS_ON_PAGE","message":"There are no results for scope 'zones/r-c' on this page."}}`

// listedVM is a zone of the listing with one VM of the bloc prod.
func listedVM(name, zone, status string) string {
	return `"zones/` + zone + `":{"instances":[{"name":"` + name + `","zone":"projects/p/zones/` + zone + `","status":"` + status +
		`","labels":{"bloc":"prod","managed-by":"ocfp"}}]}`
}

// newListingManager answers a listing of a project's VMs with the pages. A
// page's nextPageToken is the index of another one. The configured zone is r-a.
func newListingManager(t *testing.T, pages ...string) *ComputeManager {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/compute/v1/projects/p/aggregated/instances" {
			t.Errorf("asked for %s, which isn't the listing of every zone", r.URL.Path)
		}

		index, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))

		w.Header().Set("Content-Type", "application/json")

		if index >= len(pages) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"the page is refused"}}`))

			return
		}

		_, _ = w.Write([]byte(pages[index]))
	}))
	t.Cleanup(server.Close)

	api, err := compute.NewInstancesRESTClient(context.Background(), option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = api.Close() })

	return &ComputeManager{client: &Client{
		clientsLoaded: true, instancesClient: api, config: &Config{ProjectID: "p", Region: "r", Zone: "r-a"},
	}}
}

func listEveryVMOfProd(t *testing.T, pages ...string) ([]*cpi.Instance, error) {
	t.Helper()

	instances, offline, err := newListingManager(t, pages...).ListEveryInstanceAndOffline(
		context.Background(), map[string]string{"label.bloc": "prod", "label.managed-by": "ocfp"})
	if len(offline) != 0 {
		t.Errorf("named the offline nodes %v", offline)
	}

	return instances, err
}

// On Google Cloud TERMINATED is a stopped VM that still has its disks, and the
// name can be in use in a zone other than the configured one.
func TestListEveryInstanceHasAStoppedVMAndOneInAnotherZone(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		zone, status string
		want         cpi.ResourceState
	}{
		"a TERMINATED VM":      {zone: "r-a", status: "TERMINATED", want: cpi.ResourceStateStopped},
		"a VM in another zone": {zone: "r-b", status: "RUNNING", want: cpi.ResourceStateActive},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			instances, err := listEveryVMOfProd(t, `{"items":{`+listedVM("prod-artifacts", tc.zone, tc.status)+`,`+emptyZone+`}}`)
			if err != nil {
				t.Fatal(err)
			}

			if len(instances) != 1 {
				t.Fatalf("listed %d VMs, want 1", len(instances))
			}

			got := instances[0]
			if got.Name != "prod-artifacts" || got.AvailabilityZone != tc.zone || got.State != tc.want {
				t.Errorf("listed %+v, want prod-artifacts in zone %s and state %s", got, tc.zone, tc.want)
			}
		})
	}
}

func TestListEveryInstanceReadsEveryPage(t *testing.T) {
	t.Parallel()

	instances, err := listEveryVMOfProd(t,
		`{"items":{`+listedVM("one", "r-a", "RUNNING")+`},"nextPageToken":"1"}`,
		`{"warning":{"code":"NO_RESULTS_ON_PAGE"},"nextPageToken":"2"}`,
		`{"items":{`+listedVM("two", "r-b", "RUNNING")+`}}`)
	if err != nil {
		t.Fatal(err)
	}

	if len(instances) != 2 || instances[0].Name != "one" || instances[1].Name != "two" {
		t.Errorf("listed %v, want the VMs one and two", instances)
	}
}

func TestListEveryInstanceFailsWhenAZoneWasNotRead(t *testing.T) {
	t.Parallel()

	found := `"items":{` + listedVM("one", "r-a", "RUNNING") + `}`

	for name, tc := range map[string]struct {
		pages []string
		want  []string
	}{
		"unreachable":              {pages: []string{`{` + found + `,"unreachables":["projects/p/zones/r-b"]}`}, want: []string{"r-b"}},
		"a warning for the answer": {pages: []string{`{` + found + `,"warning":{"code":"PARTIAL_SUCCESS"}}`}, want: []string{"PARTIAL_SUCCESS"}},
		"a warning for the answer with its zone": {
			pages: []string{`{` + found + `,"warning":{"code":"UNREACHABLE","data":[{"key":"scope","value":"zones/r-b"}]}}`},
			want:  []string{"r-b", "UNREACHABLE"},
		},
		"a warning for a zone": {
			pages: []string{`{"items":{"zones/r-b":{"warning":{"code":"UNREACHABLE","message":"no answer"}},` + emptyZone + `}}`},
			want:  []string{"r-b", "UNREACHABLE", "no answer"},
		},
		"a code that we don't know": {pages: []string{`{"items":{"zones/r-b":{"warning":{"code":"SOMETHING_NEW"}}}}`}, want: []string{"r-b", "SOMETHING_NEW"}},
		"a warning without a code":  {pages: []string{`{"items":{"zones/r-b":{"warning":{}}}}`}, want: []string{"r-b"}},
		"two zones on two pages": {
			pages: []string{`{"unreachables":["zones/r-b"],"nextPageToken":"1"}`, `{"items":{"zones/r-d":{"warning":{"code":"UNREACHABLE"}}}}`},
			want:  []string{"r-b", "r-d"},
		},
		"a page without zones between two others": {
			pages: []string{`{` + found + `,"nextPageToken":"1"}`, `{"unreachables":["zones/r-b"],"nextPageToken":"2"}`, `{` + found + `}`},
			want:  []string{"r-b"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			instances, err := listEveryVMOfProd(t, tc.pages...)
			if !errors.Is(err, errListingIncomplete) || instances != nil {
				t.Fatalf("listed %v with the error %v, want %v alone", instances, err, errListingIncomplete)
			}

			for _, part := range tc.want {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("the error %q doesn't name %s", err, part)
				}
			}

			if strings.Contains(err.Error(), "r-c") {
				t.Errorf("the error %q names the empty zone", err)
			}
		})
	}
}

func TestListEveryInstanceFailsWhenALaterPageIsRefused(t *testing.T) {
	t.Parallel()

	instances, err := listEveryVMOfProd(t, `{"items":{`+listedVM("one", "r-a", "RUNNING")+`},"nextPageToken":"1"}`)
	if err == nil || instances != nil {
		t.Errorf("listed %v with the error %v, want the refusal alone", instances, err)
	}
}
