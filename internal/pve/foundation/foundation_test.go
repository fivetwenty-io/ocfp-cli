package foundation

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

const secret = "s3cr3t-token-value-never-printed"

// cluster is a Proxmox VE API that answers paths with data, and with a
// status where status names the path. It fails the test on any request that
// could write.
type cluster struct {
	data   map[string]any
	status map[string]int
}

func whole() cluster {
	at := map[string]int{}
	for _, p := range RolePrivileges() {
		at[p] = 1
	}

	return cluster{data: map[string]any{
		"/version":                  map[string]any{"version": "9.1.2"},
		"/access/permissions":       map[string]any{"/": at},
		"/cluster/firewall/options": map[string]any{"enable": 1},
	}, status: map[string]int{}}
}

func (c cluster) reader(t *testing.T) leftover.Getter {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("the check sent %s %s", r.Method, r.URL.Path)
		}

		if !strings.Contains(r.Header.Get("Authorization"), secret) {
			t.Errorf("%s carries no token", r.URL.Path)
		}

		path := strings.TrimPrefix(r.URL.Path, "/api2/json")

		if code, ok := c.status[path]; ok {
			http.Error(w, secret, code)

			return
		}

		data, ok := c.data[path]
		if !ok {
			t.Errorf("the check read %s", path)
			w.WriteHeader(http.StatusNotFound)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)

	g, err := leftover.Dial(&config.Config{Provider: "pve", APIEndpoint: srv.URL, AuthToken: "ocfp-cpi@pve!lab", TokenSecret: secret})
	if err != nil {
		t.Fatal(err)
	}

	return g
}

func TestAWholeFoundationPasses(t *testing.T) {
	g := whole().reader(t)

	version, err := Token(context.Background(), g)
	if err != nil || version != "9.1.2" {
		t.Fatalf("Token = %q, %v", version, err)
	}

	missing, err := Missing(context.Background(), g)
	if err != nil || len(missing) != 0 {
		t.Fatalf("Missing = %v, %v", missing, err)
	}

	on, err := Firewall(context.Background(), g)
	if err != nil || !on {
		t.Fatalf("Firewall = %v, %v", on, err)
	}
}

func TestARefusedTokenIsToldFromAClusterThatDoesNotAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		refused bool
	}{"401": {http.StatusUnauthorized, true}, "500": {http.StatusInternalServerError, false}} {
		t.Run(name, func(t *testing.T) {
			c := whole()
			c.status["/version"] = tc.status

			_, err := Token(context.Background(), c.reader(t))
			if err == nil || errors.Is(err, ErrToken) != tc.refused {
				t.Fatalf("err = %v, want ErrToken %v", err, tc.refused)
			}

			if strings.Contains(err.Error(), secret) {
				t.Fatalf("the error repeats what the server said: %v", err)
			}
		})
	}
}

func TestMissingListsEachPrivilegeTheTokenLacksAtTheRoot(t *testing.T) {
	c := whole()
	at := maps.Clone(c.data["/access/permissions"].(map[string]any)["/"].(map[string]int))
	delete(at, "VM.Backup")
	at["Pool.Audit"] = 0
	c.data["/access/permissions"] = map[string]any{"/": at, "/storage/local": map[string]int{"VM.Backup": 1}}

	missing, err := Missing(context.Background(), c.reader(t))
	if err != nil || !slices.Equal(missing, []string{"Pool.Audit", "VM.Backup"}) {
		t.Fatalf("Missing = %v, %v", missing, err)
	}

	c.data["/access/permissions"] = map[string]any{}

	missing, err = Missing(context.Background(), c.reader(t))
	if err != nil || len(missing) != len(RolePrivileges()) {
		t.Fatalf("a token with no grant lacks %v, %v", missing, err)
	}
}

func TestAnAnswerOfAnotherShapeIsNoPass(t *testing.T) {
	c := whole()
	for path := range c.data {
		c.data[path] = []string{"unexpected"}
	}

	g := c.reader(t)

	if _, err := Token(context.Background(), g); err == nil {
		t.Error("Token passed")
	}

	if _, err := Missing(context.Background(), g); err == nil {
		t.Error("Missing passed")
	}

	if on, err := Firewall(context.Background(), g); err == nil || on {
		t.Error("Firewall passed")
	}
}

func TestTheFirewallIsOffUntilItIsEnabled(t *testing.T) {
	for name, tc := range map[string]struct {
		options map[string]any
		on      bool
	}{
		"never set": {map[string]any{}, false},
		"off":       {map[string]any{"enable": 0}, false},
		"on":        {map[string]any{"enable": 1}, true},
		"on, text":  {map[string]any{"enable": "1"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := whole()
			c.data["/cluster/firewall/options"] = tc.options

			on, err := Firewall(context.Background(), c.reader(t))
			if err != nil || on != tc.on {
				t.Fatalf("Firewall = %v, %v", on, err)
			}
		})
	}
}
