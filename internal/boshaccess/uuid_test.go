package boshaccess

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

const (
	labMgmtUUID = "11111111-aaaa-4bbb-8ccc-000000000001"
	labOCFUUID  = "22222222-aaaa-4bbb-8ccc-000000000002"
)

// fakeDirector serves /info as a director with uuid does, and fails the
// test when a request carries a login or asks for anything else. It returns
// the director's exodus.
func fakeDirector(t *testing.T, status int, info, secret string) map[string]any {
	t.Helper()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/info" || r.Header.Get("Authorization") != "" {
			t.Errorf("the director got %s %s, with a login: %t", r.Method, r.URL.Path, r.Header.Get("Authorization") != "")
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(info))
	}))
	t.Cleanup(srv.Close)

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))

	out := directorExodus(ca, "10.0.0.6", secret)
	out["url"] = srv.URL

	return out
}

func TestReadUUIDsAsksEachDirectorWithoutALogin(t *testing.T) {
	t.Parallel()

	mgmt := fakeDirector(t, http.StatusOK, `{"name":"lab-mgmt","uuid":"`+strings.ToUpper(labMgmtUUID)+`"}`, mgmtSecret)
	ocf := fakeDirector(t, http.StatusOK, `{"name":"lab-ocf","uuid":"`+labOCFUUID+`"}`, ocfSecret)

	// The read needs no client, so a director without one still answers.
	delete(ocf, KeyClientSecret)

	r := &fakeExodus{exodus: map[string]map[string]any{"lab-mgmt": mgmt, "lab-ocf": ocf}}

	got, unread, err := ReadUUIDs(context.Background(), Options{DeploymentsDir: labDeployments(t), Reader: r})
	if err != nil {
		t.Fatal(err)
	}

	want := []DirectorUUID{{Name: "lab-mgmt", UUID: labMgmtUUID}, {Name: "lab-ocf", UUID: labOCFUUID}}
	if !slices.Equal(got, want) || len(unread) != 0 {
		t.Errorf("ReadUUIDs = %v, unread %v, want %v", got, unread, want)
	}
}

// One director that can't be read must not hide the others, and it must be
// named, because its VMs can't be recognized without it.
func TestReadUUIDsNamesEachDirectorItCannotRead(t *testing.T) {
	t.Parallel()

	good := fakeDirector(t, http.StatusOK, `{"uuid":"`+labOCFUUID+`"}`, ocfSecret)

	stopped := fakeDirector(t, http.StatusOK, `{}`, mgmtSecret)
	stopped["url"] = "https://127.0.0.1:1"

	untrusted := fakeDirector(t, http.StatusOK, `{"uuid":"`+labMgmtUUID+`"}`, mgmtSecret)
	untrusted["ca_cert"] = testCA(t)

	noURL := directorExodus(testCA(t), "10.0.0.6", mgmtSecret)
	delete(noURL, KeyURL)

	for name, mgmt := range map[string]map[string]any{
		"no exodus":          nil,
		"no address":         noURL,
		"no answer":          stopped,
		"a server error":     fakeDirector(t, http.StatusInternalServerError, `{}`, mgmtSecret),
		"no UUID":            fakeDirector(t, http.StatusOK, `{"name":"lab-mgmt"}`, mgmtSecret),
		"a UUID that is not": fakeDirector(t, http.StatusOK, `{"uuid":"lab-mgmt"}`, mgmtSecret),
		"another CA":         untrusted,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := &fakeExodus{exodus: map[string]map[string]any{"lab-ocf": good}}
			if mgmt != nil {
				r.exodus["lab-mgmt"] = mgmt
			}

			got, unread, err := ReadUUIDs(context.Background(), Options{DeploymentsDir: labDeployments(t), Reader: r})
			if err != nil {
				t.Fatal(err)
			}

			if want := []DirectorUUID{{Name: "lab-ocf", UUID: labOCFUUID}}; !slices.Equal(got, want) {
				t.Errorf("found %v, want %v", got, want)
			}

			if !slices.Equal(unread, []string{"lab-mgmt"}) {
				t.Errorf("unread = %v, want lab-mgmt", unread)
			}
		})
	}
}

// A director that is being built may own VMs already, so it is unread
// rather than left out.
func TestReadUUIDsNamesAPendingDirectorUnasked(t *testing.T) {
	t.Parallel()

	r := &fakeExodus{exodus: map[string]map[string]any{
		"lab-ocf": fakeDirector(t, http.StatusOK, `{"uuid":"`+labOCFUUID+`"}`, ocfSecret),
	}}

	got, unread, err := ReadUUIDs(context.Background(), Options{
		DeploymentsDir: labDeployments(t), Reader: r,
		Pending: func(_, env string) bool { return env == "lab-mgmt" },
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 1 || !slices.Equal(unread, []string{"lab-mgmt"}) || !slices.Equal(r.asked, []string{"bosh/lab-ocf"}) {
		t.Errorf("found %v, unread %v, asked %v", got, unread, r.asked)
	}
}

func TestReadUUIDsFailsWhenTheDeploymentsCannotBeListed(t *testing.T) {
	t.Parallel()

	_, _, err := ReadUUIDs(context.Background(), Options{DeploymentsDir: labDeployments(t) + "/bosh/lab-mgmt.yml", Reader: &fakeExodus{}})
	if err == nil {
		t.Error("ReadUUIDs answered from a directory it cannot list")
	}
}
