package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/pve"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
	"github.com/spf13/viper"
)

// tdcBloc is the bloc every test in this file tears down.
const tdcBloc = "lab-one"

// tdcPVE is a fake Proxmox API for a whole teardown command. It answers only
// under /api2/json, as a real one does, and refuses everything else with the
// answer Proxmox gives for an unknown path.
type tdcPVE struct {
	mu sync.Mutex

	// data maps a path under /api2/json to what a read of it returns.
	data map[string]interface{}

	// status maps a path under /api2/json to an error status for reads.
	status map[string]int

	// changes records every request that is not a read.
	changes []string
}

func (f *tdcPVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	path, underAPI := strings.CutPrefix(r.URL.Path, "/api2/json")
	if !underAPI {
		http.Error(w, "no such file '"+r.URL.Path+"'", http.StatusInternalServerError)

		return
	}

	if r.Method != http.MethodGet {
		f.changes = append(f.changes, r.Method+" "+path)
	}

	if status, failed := f.status[path]; failed {
		http.Error(w, "refused", status)

		return
	}

	data, known := f.data[path]
	if !known {
		http.Error(w, "no such resource '"+path+"'", http.StatusNotImplemented)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": data})
}

func (f *tdcPVE) changed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.changes...)
}

// newTdcPVE is a one-node cluster with no guests at all.
func newTdcPVE() *tdcPVE {
	return &tdcPVE{
		status: map[string]int{},
		data: map[string]interface{}{
			"/version":                 map[string]interface{}{"version": "8.4"},
			"/nodes":                   []interface{}{map[string]interface{}{"node": "pve1", "status": "online"}},
			"/nodes/pve1/qemu":         []interface{}{},
			"/nodes/pve1/network":      []interface{}{},
			"/cluster/firewall/groups": []interface{}{},
		},
	}
}

// tdcRun runs "ocfp teardown" with args against the fake. The api_endpoint in
// the bloc's config is the fake's address followed by suffix, and the state
// file holds the given resources. It returns what the command printed.
func tdcRun(t *testing.T, fake *tdcPVE, suffix string, resources []*state.Resource, args ...string) (string, error) {
	t.Helper()

	return tdcRunWith(t, fake, suffix, func() { tdcWriteState(t, resources) }, args...)
}

// tdcRunWith is tdcRun with the state left to setup, which runs once the
// test's home is in place.
func tdcRunWith(t *testing.T, fake *tdcPVE, suffix string, setup func(), args ...string) (string, error) {
	t.Helper()

	home := isolateXDGEnv(t)

	if _, err := cpi.Get("pve"); err != nil {
		if err = pve.Register(); err != nil {
			t.Fatal(err)
		}
	}

	viper.Reset()
	t.Cleanup(viper.Reset)

	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	configPath := filepath.Join(home, "config.yml")

	// The second bloc is configured and has no guests. It comes first, because
	// some tests add keys to the end of the file.
	body := fmt.Sprintf(`blocs:
  %s-two:
    provider: pve
  %s:
    provider: pve
    api_endpoint: %q
    region: pve1
    auth_token: "ocfp@pve!check"
    token_secret: "00000000-0000-0000-0000-000000000001"
`, tdcBloc, tdcBloc, server.URL+suffix)

	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	setup()

	cmd := NewTeardownCmd()
	cmd.SilenceErrors = true
	cmd.SetArgs(args)

	viper.Set("bloc", tdcBloc)
	viper.Set("config", configPath)
	viper.Set("no_log", true)

	var err error

	out := captureStdout(t, func() { err = cmd.Execute() })

	return out, err
}

func tdcWriteState(t *testing.T, resources []*state.Resource) {
	t.Helper()

	if len(resources) == 0 {
		return
	}

	dir, err := state.GetStateDir(tdcBloc)
	if err != nil {
		t.Fatal(err)
	}

	manager, err := state.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = manager.Load(tdcBloc); err != nil {
		t.Fatal(err)
	}

	for _, resource := range resources {
		if err = manager.AddResource(resource); err != nil {
			t.Fatal(err)
		}
	}

	if err = manager.Save(); err != nil {
		t.Fatal(err)
	}
}

func tdcSecurityGroup() *state.Resource {
	return &state.Resource{ID: "lab-one-bosh", Type: "security_group", Name: "lab-one-bosh", Provider: "pve"}
}

// A bloc whose guests are gone can still own networks, security groups, and
// buckets, so a teardown has to go on and look for them.
func TestTeardownCommand_GoesOnWhenTheGuestsAreGone(t *testing.T) {
	out, err := tdcRun(t, newTdcPVE(), "/api2/json", []*state.Resource{tdcSecurityGroup()}, "--dry-run", "--output", "json")
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}

	if !strings.Contains(out, "lab-one-bosh") {
		t.Fatalf("the plan leaves out the recorded security group:\n%s", out)
	}
}

// A probe that can't read the bloc's guests stops the teardown before it
// changes anything, in a dry run and in a real one.
func TestTeardownCommand_StopsWhenTheProbeFails(t *testing.T) {
	for _, args := range [][]string{{"--dry-run"}, {"--force"}, {"--nuke", "--force"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			fake := newTdcPVE()
			fake.status["/nodes/pve1/qemu"] = http.StatusInternalServerError

			out, err := tdcRun(t, fake, "", []*state.Resource{tdcSecurityGroup()}, args...)
			if err == nil {
				t.Fatalf("teardown succeeded without reading the guests:\n%s", out)
			}

			for _, want := range []string{"pve1", tdcBloc, "nothing was deleted"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error lacks %q: %v", want, err)
				}
			}

			if changes := fake.changed(); len(changes) != 0 {
				t.Errorf("teardown changed something: %v", changes)
			}

			if strings.Contains(out, "completed") {
				t.Errorf("the output claims the teardown completed:\n%s", out)
			}
		})
	}
}

// A state file that can't be read holds resources nobody can name, so it is
// not the same as a bloc without one.
func TestTeardownCommand_StopsOnAStateFileItCannotRead(t *testing.T) {
	for _, args := range [][]string{{"--dry-run"}, {"--nuke", "--force", "--dry-run"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var path string

			_, err := tdcRunWith(t, newTdcPVE(), "", func() {
				dir, err := state.GetStateDir(tdcBloc)
				if err != nil {
					t.Fatal(err)
				}

				tdcWriteState(t, []*state.Resource{tdcSecurityGroup()})

				files, err := filepath.Glob(filepath.Join(dir, "*"))
				if err != nil || len(files) != 1 {
					t.Fatalf("state files: %v, %v", files, err)
				}

				path = files[0]

				if err = os.WriteFile(path, []byte("{ not: [a state file"), 0o600); err != nil {
					t.Fatal(err)
				}
			}, args...)
			if err == nil {
				t.Fatal("teardown succeeded without its state file")
			}

			if !strings.Contains(err.Error(), filepath.Dir(path)) {
				t.Errorf("the error doesn't say where the state file is: %v", err)
			}
		})
	}
}

// The bloc's own node answers and another node in the cluster doesn't. A guest
// of the bloc can be on that node, so the plan can't be complete.
func TestTeardownCommand_FailsWhenAnotherNodeDoesNotAnswer(t *testing.T) {
	for _, args := range [][]string{{"--nuke", "--force", "--dry-run"}, {"--dry-run"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			fake := newTdcPVE()
			fake.data["/nodes"] = []interface{}{
				map[string]interface{}{"node": "pve1", "status": "online"},
				map[string]interface{}{"node": "pve2", "status": "online"},
			}
			fake.data["/nodes/pve1/storage/local-zfs/content"] = []interface{}{}
			fake.status["/nodes/pve2/qemu"] = http.StatusInternalServerError

			_, err := tdcRun(t, fake, "", nil, args...)
			if err == nil || !strings.Contains(err.Error(), "pve2") {
				t.Fatalf("teardown error = %v, want one that names pve2", err)
			}
		})
	}
}
