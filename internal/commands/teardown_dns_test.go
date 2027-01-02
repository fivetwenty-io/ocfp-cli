package commands

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cloudflare"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// The bloc's DNS settings, for each of the two ways its apps are reached.
const (
	tddTailscale = `    tailscale:
      enabled: true
    ingress:
      provider: tailscale
    fqdns:
      base: lab.example.com
    cloudflare:
      zone: example.com
      api_token: "cf-test-token"
`
	tddTunnel = `    cloudflare:
      enabled: true
      zone: example.com
      api_token: "cf-test-token"
      apps_domain: apps.example.com
      system_domain: system.example.com
`
)

// tddCloudflare is a fake Cloudflare API in which every record exists. The ID
// of a record is its name.
type tddCloudflare struct {
	mu sync.Mutex

	// refuse holds the path endings whose deletion is refused.
	refuse []string

	// deleted records the path of every deletion that worked.
	deleted []string

	// requests counts all requests.
	requests int
}

func (c *tddCloudflare) Do(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.requests++

	status, body := http.StatusOK, `{"success":true,"errors":[],"result":[]}`

	switch {
	case req.Method == http.MethodDelete:
		refused := slices.ContainsFunc(c.refuse, func(end string) bool { return strings.HasSuffix(req.URL.Path, end) })
		if refused {
			status, body = http.StatusForbidden, `{"success":false,"errors":[{"code":10000}],"result":null}`
		} else {
			c.deleted = append(c.deleted, req.URL.Path)
		}
	case strings.HasSuffix(req.URL.Path, "/zones"):
		body = `{"success":true,"errors":[],"result":[{"id":"zone1","account":{"id":"acct1"}}]}`
	case strings.HasSuffix(req.URL.Path, "/dns_records"):
		body = `{"success":true,"errors":[],"result":[{"id":"` + req.URL.Query().Get("name") + `"}]}`
	}

	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// has reports whether something whose path has this ending was deleted.
func (c *tddCloudflare) has(end string) bool {
	return slices.ContainsFunc(c.deleted, func(path string) bool { return strings.HasSuffix(path, end) })
}

// tddVault is a fake vault that holds the bloc's tunnel. It records what is
// written, and answers every request with status when that is set.
type tddVault struct {
	mu      sync.Mutex
	status  int
	written []string
}

func (v *tddVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()

	switch {
	case v.status != 0:
		http.Error(w, `{"errors":["refused"]}`, v.status)
	case r.URL.Path == "/v1/sys/mounts":
		_, _ = w.Write([]byte(`{"data":{"secret/":{"type":"kv","options":{"version":"1"}}}}`))
	case r.URL.Path != "/v1/secret/config/"+tdcBloc+"/cloudflare":
		http.Error(w, `{"errors":[]}`, http.StatusNotFound)
	case r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": map[string]interface{}{
			"tunnel_id": "tunnel1", "account_id": "acct1", "tunnel_token": "not-a-real-token",
		}})
	default:
		v.written = append(v.written, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}
}

type tddRun struct {
	cloudflare *tddCloudflare
	vault      *tddVault
	pve        *tdcPVE

	// settings is the bloc's DNS configuration.
	settings string

	// answer is what the operator types at the question.
	answer string

	// resources is what the state file holds.
	resources []*state.Resource
}

func newTddRun(settings string) *tddRun {
	fake := newTdcPVE()
	fake.data["/nodes/pve1/storage/local-zfs/content"] = []interface{}{}

	return &tddRun{cloudflare: &tddCloudflare{}, vault: &tddVault{}, pve: fake, settings: settings}
}

// run runs a teardown with args and returns what it showed on stdout and
// stderr together.
func (r *tddRun) run(t *testing.T, args ...string) (string, error) {
	t.Helper()

	server := httptest.NewServer(r.vault)
	t.Cleanup(server.Close)

	t.Setenv("VAULT_ADDR", server.URL)
	t.Setenv("VAULT_TOKEN", "test-token")

	original := newCloudflareClient
	newCloudflareClient = func(token string) *cloudflare.Client { return cloudflare.NewClient(token, r.cloudflare) }

	t.Cleanup(func() { newCloudflareClient = original })

	stdin := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(stdin, []byte(r.answer), 0o600); err != nil {
		t.Fatal(err)
	}

	file, err := os.Open(stdin)
	if err != nil {
		t.Fatal(err)
	}

	originalStdin := os.Stdin
	os.Stdin = file

	t.Cleanup(func() {
		os.Stdin = originalStdin

		_ = file.Close()
	})

	var out string

	shown := captureStderr(t, func() {
		out, err = tdcRunWith(t, r.pve, "", func() {
			tdcWriteState(t, r.resources)

			config, openErr := os.OpenFile(filepath.Join(os.Getenv("HOME"), "config.yml"), os.O_APPEND|os.O_WRONLY, 0o600)
			if openErr != nil {
				t.Fatal(openErr)
			}

			if _, openErr = config.WriteString(r.settings); openErr != nil {
				t.Fatal(openErr)
			}

			if openErr = config.Close(); openErr != nil {
				t.Fatal(openErr)
			}
		}, args...)
	})

	return out + shown, err
}

// The DNS records and the tunnel used to go before the question was asked, so
// that a teardown the operator declined had already taken the bloc offline.
func TestTeardownCommand_AsksBeforeItRemovesDNS(t *testing.T) {
	for name, settings := range map[string]string{"tailscale": tddTailscale, "tunnel": tddTunnel} {
		for with, resources := range map[string][]*state.Resource{" and a resource": {tdcSecurityGroup()}, " alone": nil} {
			t.Run(strings.ReplaceAll(name+with, " ", "-"), func(t *testing.T) {
				run := newTddRun(settings)
				run.resources, run.answer = resources, "n\n"

				out, err := run.run(t)
				if !errors.Is(err, ErrTeardownCanceled) {
					t.Errorf("teardown error = %v, want ErrTeardownCanceled", err)
				}

				if len(run.cloudflare.deleted) != 0 || len(run.vault.written) != 0 {
					t.Errorf("a declined teardown deleted %v and wrote %v", run.cloudflare.deleted, run.vault.written)
				}

				// The question is only worth asking when it says what goes.
				if !strings.Contains(out, "example.com") {
					t.Errorf("the plan doesn't name the DNS records:\n%s", out)
				}
			})
		}
	}
}

func TestTeardownCommand_RemovesDNSAfterAYes(t *testing.T) {
	for _, resources := range [][]*state.Resource{{tdcSecurityGroup()}, nil} {
		run := newTddRun(tddTailscale)
		run.resources, run.answer = resources, "y\n"

		if out, err := run.run(t); err != nil {
			t.Fatalf("teardown: %v\n%s", err, out)
		}

		if !run.cloudflare.has("/lab.example.com") || !run.cloudflare.has("/*.lab.example.com") {
			t.Errorf("deleted %v, want both A records", run.cloudflare.deleted)
		}
	}

	run := newTddRun(tddTunnel)

	if out, err := run.run(t, "--force"); err != nil {
		t.Fatalf("teardown: %v\n%s", err, out)
	}

	for _, end := range []string{"/*.apps.example.com", "/*.system.example.com", "/cfd_tunnel/tunnel1"} {
		if !run.cloudflare.has(end) {
			t.Errorf("deleted %v, want %s among them", run.cloudflare.deleted, end)
		}
	}

	if len(run.vault.written) != 1 {
		t.Errorf("wrote %v, want the tunnel's keys cleared", run.vault.written)
	}
}

func TestTeardownCommand_ADryRunNamesTheDNSAndLeavesIt(t *testing.T) {
	run := newTddRun(tddTunnel)

	out, err := run.run(t, "--dry-run")
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}

	if run.cloudflare.requests != 0 || len(run.vault.written) != 0 {
		t.Errorf("a dry run made %d Cloudflare requests and wrote %v", run.cloudflare.requests, run.vault.written)
	}

	if !strings.Contains(out, "*.apps.example.com") {
		t.Errorf("the plan doesn't name the DNS records:\n%s", out)
	}
}

// A DNS record that stays doesn't stop the rest of the teardown, but it is a
// failed deletion like any other. The tunnel's keys stay in the vault, because
// the next run needs them to find what is left.
func TestTeardownCommand_FailsWhenADNSRecordStays(t *testing.T) {
	run := newTddRun(tddTunnel)
	run.resources = []*state.Resource{tdcSecurityGroup()}
	run.cloudflare.refuse = []string{"/*.apps.example.com"}

	out, err := run.run(t, "--force")
	if !errors.Is(err, ErrTeardownIncomplete) || !strings.Contains(err.Error(), "*.apps.example.com") {
		t.Fatalf("teardown error = %v, want one that names the record", err)
	}

	if strings.Contains(err.Error(), "*.system.example.com") {
		t.Errorf("the error names a record that was deleted: %v", err)
	}

	if len(run.vault.written) != 0 {
		t.Errorf("the tunnel's keys were cleared: %v", run.vault.written)
	}

	if !strings.Contains(out, "1/1 resources deleted") {
		t.Errorf("the rest of the teardown didn't run:\n%s", out)
	}
}

// Without the vault teardown can't tell which tunnel is the bloc's. That must
// not block it, so it goes on and names what it left in place.
func TestTeardownCommand_NamesTheDNSItCannotReach(t *testing.T) {
	run := newTddRun(tddTunnel)
	run.vault.status = http.StatusForbidden

	out, err := run.run(t, "--force")
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}

	if strings.Contains(out, "successfully") || !strings.Contains(out, "left these in place: DNS record *.apps.example.com") {
		t.Errorf("the closing message doesn't name the records left in place:\n%s", out)
	}

	if strings.Contains(out, "not-a-real-token") || strings.Contains(out, "cf-test-token") {
		t.Error("the output shows a token")
	}
}

// A run that stops for another bloc's machines stops before the DNS too.
func TestTeardownCommand_LeavesTheDNSWhenMachinesWouldBeStranded(t *testing.T) {
	run := newTddRun(tddTailscale)
	run.pve.data["/nodes/pve1/qemu"] = []interface{}{
		map[string]interface{}{
			"vmid": 101, "name": "lab-one-bastion", "status": "stopped", "tags": "bloc--lab-one",
		},
		map[string]interface{}{
			"vmid": 201, "name": "x-ocf-cf-0", "status": "stopped", "tags": "deployment--x-ocf-cf;director--lab-one-mgmt-bosh",
		},
	}

	out, err := run.run(t, "--force")
	if !errors.Is(err, ErrTeardownStranded) {
		t.Fatalf("teardown error = %v, want ErrTeardownStranded\n%s", err, out)
	}

	if len(run.cloudflare.deleted) != 0 || len(run.vault.written) != 0 {
		t.Errorf("a stopped teardown deleted %v and wrote %v", run.cloudflare.deleted, run.vault.written)
	}
}
