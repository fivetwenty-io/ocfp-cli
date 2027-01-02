package guestid

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
)

const (
	mgmtUUID = "11111111-aaaa-4bbb-8ccc-000000000001"
	ocfUUID  = "22222222-aaaa-4bbb-8ccc-000000000002"
	stateID  = "33333333-aaaa-4bbb-8ccc-000000000003"
)

// labState is a create-env state of a director with one VM.
const labState = `{"director_id":"` + stateID + `","current_vm_cid":"3100-0a1b2c3d-4e5f6a7b"}`

// exodus answers the exodus of each environment it holds.
type exodus map[string]map[string]any

func (e exodus) Exodus(_ context.Context, _, env string) (map[string]any, error) {
	if out, ok := e[env]; ok {
		return out, nil
	}

	return nil, errors.New("there is no exodus")
}

// director serves /info with uuid and returns the director's exodus.
func director(t *testing.T, uuid string) map[string]any {
	t.Helper()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"director","uuid":"` + uuid + `"}`))
	}))
	t.Cleanup(srv.Close)

	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	return map[string]any{"url": srv.URL, "ca_cert": string(ca)}
}

// write writes body to path under root.
func write(t *testing.T, root, path, body string) {
	t.Helper()

	full := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadTakesOnlyTheBlocsDirectors(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		state     string
		createEnv []guests.Director
		unread    []string
	}{
		"with the create-env state": {labState, []guests.Director{{Name: "lab-mgmt", UUID: stateID}}, []string{"lab-ocf-edge"}},
		"without it":                {"", nil, []string{"lab-mgmt", "lab-ocf-edge"}},
		"with one that is not JSON": {"director_id: x", nil, []string{"lab-mgmt", "lab-ocf-edge"}},
		"with one without an ID":    {`{"current_vm_cid":"3100"}`, nil, []string{"lab-mgmt", "lab-ocf-edge"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			write(t, root, "bosh/.genesis/config", "---\ndeployment_type: bosh\n")

			for _, env := range []string{"lab-mgmt", "lab-ocf", "lab-ocf-edge", "other-mgmt"} {
				write(t, root, "bosh/"+env+".yml", "---\nkit:\n  name: bosh\ngenesis:\n  env: "+env+"\n")
			}

			// The state of another bloc's director is never taken.
			write(t, root, "bosh/.genesis/manifests/other-mgmt-state.json", labState)

			if c.state != "" {
				write(t, root, "bosh/.genesis/manifests/lab-mgmt-state.json", c.state)
			}

			r := exodus{"lab-mgmt": director(t, mgmtUUID), "lab-ocf": director(t, ocfUUID), "other-mgmt": director(t, stateID)}

			got, err := Read(t.Context(), "lab", root, r, nil)
			if err != nil {
				t.Fatal(err)
			}

			want := guests.Identity{
				Bloc:      "lab",
				Directors: []guests.Director{{Name: "lab-mgmt", UUID: mgmtUUID}, {Name: "lab-ocf", UUID: ocfUUID}},
				CreateEnv: c.createEnv, Unread: c.unread,
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("the identity is\n%+v, want\n%+v", got, want)
			}
		})
	}
}

// TestStateTellsNoStateFromABadOne keeps the two apart, because a director
// without a state file is brought back in another way.
func TestStateTellsNoStateFromABadOne(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if _, err := State(dir, "lab-mgmt"); !errors.Is(err, ErrNoState) {
		t.Errorf("without a state file: %v", err)
	}

	write(t, dir, ".genesis/manifests/lab-mgmt-state.json", "{")

	if _, err := State(dir, "lab-mgmt"); !errors.Is(err, ErrStateUnread) {
		t.Errorf("with one that is cut off: %v", err)
	}

	write(t, dir, ".genesis/manifests/lab-mgmt-state.json", labState)

	got, err := State(dir, "lab-mgmt")
	if err != nil || got.VMID != 3100 || got.VMToken != "4e5f6a7b" || got.DirectorID != stateID {
		t.Errorf("the state is %+v, %v", got, err)
	}
}

func TestLoginNamesTheTokenOrTheUser(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		cfg  config.Config
		want string
	}{
		"a token":                {config.Config{AuthToken: "ocfp@pve!cpi", TokenSecret: "s", Username: "ocfp"}, "ocfp@pve!cpi"},
		"a user":                 {config.Config{Username: "ocfp@pve", Password: "p"}, "ocfp@pve"},
		"a user without a realm": {config.Config{Username: "ocfp", Password: "p"}, "ocfp@pam"},
		// Dial logs in as the user when the token has no secret.
		"half a token and a user": {config.Config{AuthToken: "ocfp@pve!cpi", Username: "ocfp@pam", Password: "p"}, "ocfp@pam"},
		"nothing":                 {config.Config{}, ""},
	} {
		if got := Login(&c.cfg); got != c.want {
			t.Errorf("with %s the name is %q, want %q", name, got, c.want)
		}
	}
}

func TestHostMACsAreAddresses(t *testing.T) {
	t.Parallel()

	for _, m := range HostMACs() {
		if len(m) < len("00:00:00:00:00:00") || strings.ToLower(m) != m {
			t.Errorf("%q is no address", m)
		}
	}
}
