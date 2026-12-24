package boshread_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/boshread"
)

// secretValue stands in every field a read must not pass on.
const secretValue = "do-not-pass-on"

var answers = map[string]string{
	"/orphan_disks":             `[{"disk_cid":"disk-1","size":1024,"az":"z1","deployment_name":"cf","instance_name":"db/0","orphaned_at":"t1","cloud_properties":{"k":"` + secretValue + `"}}]`,
	"/orphaned_vms":             `[{"cid":"vm-1","orphaned_at":"t1","az":"z1","deployment_name":"cf","instance_name":"router/0","ip_addresses":["10.0.0.9"]}]`,
	"/networks":                 `[{"name":"net-1","type":"manual","created_at":"t0","orphaned_at":"t1","subnets":["` + secretValue + `"]}]`,
	"/resurrection":             `{"resurrection":false}`,
	"/cleanup/dryrun":           `{"releases":[{"name":"bpm","versions":["1","2"]}],"stemcells":[{"name":"s","version":"9","cid":"sc-1"}],"compiled_packages":[{"package_name":"p","stemcell_os":"ubuntu","stemcell_version":"9"}],"orphaned_disks":[{"disk_cid":"disk-1","size":5}],"orphaned_vms":[{"cid":"vm-1"}],"exported_releases":["` + secretValue + `"]}`,
	"/deployments":              `[{"name":"cf"},{"name":"broken"}]`,
	"/deployments/cf/snapshots": `[{"job":"db","index":0,"uuid":"u1","snapshot_cid":"snap-1","created_at":"t1","clean":true}]`,
	"/deployments/cf/variables": `[{"id":"7","name":"/lab/cf/admin_password","value":"` + secretValue + `"}]`,
	"/deployments/cf/problems":  `[{"id":3,"type":"missing_vm","description":"VM vm-2 is missing","instance_group":"router","data":{"k":"` + secretValue + `"},"resolutions":[{"name":"recreate_vm","plan":"Recreate VM"}]}]`,
}

type login struct{ url, ca string }

func (l login) Name() string                { return "lab-mgmt" }
func (l login) Endpoints() (string, string) { return l.url, l.url }
func (l login) CAs() string                 { return l.ca }
func (l login) Client() (string, string)    { return "admin", "admin-secret" }

// director serves a director and its UAA, and records every request made
// of the director.
func director(t *testing.T) (login, func() []string) {
	t.Helper()

	var (
		mu   sync.Mutex
		seen []string
	)

	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/oauth/token" {
			_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"bearer","expires_in":600}`))

			return
		}

		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()

		body, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":600000,"description":"` + secretValue + `"}`))

			return
		}

		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}))

	return login{url: s.URL, ca: ca}, func() []string {
		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(seen)
	}
}

func TestEveryKindReadsWithGETsAndPassesOnAllowedFieldsOnly(t *testing.T) {
	t.Parallel()

	want := map[boshread.Kind]string{
		"orphan-disks":      `[{"cid":"disk-1","size":1024,"az":"z1","deployment":"cf","instance":"db/0","orphanedAt":"t1"}]`,
		"orphaned-vms":      `[{"cid":"vm-1","az":"z1","deployment":"cf","instance":"router/0","orphanedAt":"t1"}]`,
		"orphaned-networks": `[{"name":"net-1","type":"manual","createdAt":"t0","orphanedAt":"t1"}]`,
		"resurrection":      `[{"paused":true}]`,
		"snapshots":         `[{"cid":"snap-1","deployment":"cf","instance":"db/u1","createdAt":"t1","clean":true}]`,
		"variables":         `[{"id":"7","name":"/lab/cf/admin_password","deployment":"cf"}]`,
		"problems":          `[{"id":"3","type":"missing_vm","description":"VM vm-2 is missing","deployment":"cf","instance":"router","resolutions":["recreate_vm"]}]`,
		"cleanup": `[{"category":"release","name":"bpm","version":"1"},{"category":"release","name":"bpm","version":"2"},` +
			`{"category":"stemcell","name":"s","version":"9","cid":"sc-1"},{"category":"compiled-package","name":"p","version":"ubuntu/9"},` +
			`{"category":"orphaned-disk","cid":"disk-1","size":5},{"category":"orphaned-vm","cid":"vm-1"}]`,
	}
	want["cleanup-all"] = want["cleanup"]

	if len(want) != len(boshread.Kinds()) {
		t.Fatalf("the closed list holds %v", boshread.Kinds())
	}

	for _, kind := range boshread.Kinds() {
		l, seen := director(t)

		got, err := boshread.Read(context.Background(), l, kind)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}

		items, err := json.Marshal(got.Items)
		if err != nil {
			t.Fatal(err)
		}

		if !jsonEqual(t, string(items), want[kind]) {
			t.Errorf("%s answers %s, want %s", kind, items, want[kind])
		}

		whole, _ := json.Marshal(got)
		if strings.Contains(string(whole), secretValue) {
			t.Errorf("%s passes on a field it does not allow", kind)
		}

		walked := kind == "snapshots" || kind == "variables" || kind == "problems"
		if walked != slices.Equal(got.Skipped, []string{"broken"}) {
			t.Errorf("%s skipped %v", kind, got.Skipped)
		}

		for _, r := range seen() {
			if !strings.HasPrefix(r, "GET ") {
				t.Errorf("%s sent %s", kind, r)
			}
		}
	}
}

func TestCleanupAllAsksForEverything(t *testing.T) {
	t.Parallel()

	for kind, all := range map[boshread.Kind]bool{"cleanup": false, "cleanup-all": true} {
		l, seen := director(t)

		if _, err := boshread.Read(context.Background(), l, kind); err != nil {
			t.Fatal(err)
		}

		if got := strings.Contains(strings.Join(seen(), " "), "remove_all=true"); got != all {
			t.Errorf("%s asked %v", kind, seen())
		}
	}
}

func TestAKindOutsideTheListAsksNothing(t *testing.T) {
	t.Parallel()

	l, seen := director(t)

	_, err := boshread.Read(context.Background(), l, "/deployments/cf/variables")
	if !errors.Is(err, boshread.ErrKind) || len(seen()) != 0 {
		t.Errorf("got %v after %v", err, seen())
	}
}

func TestAFailedReadNamesNothingTheDirectorSaid(t *testing.T) {
	t.Parallel()

	l, _ := director(t)
	l.url += "/nowhere"

	_, err := boshread.Read(context.Background(), l, "orphan-disks")
	if !errors.Is(err, boshread.ErrRead) || strings.Contains(err.Error(), secretValue) {
		t.Errorf("got %v", err)
	}
}

func jsonEqual(t *testing.T, a, b string) bool {
	t.Helper()

	var x, y any

	if err := json.Unmarshal([]byte(a), &x); err != nil {
		t.Fatal(err)
	}

	if err := json.Unmarshal([]byte(b), &y); err != nil {
		t.Fatal(err)
	}

	xs, _ := json.Marshal(x)
	ys, _ := json.Marshal(y)

	return string(xs) == string(ys)
}
