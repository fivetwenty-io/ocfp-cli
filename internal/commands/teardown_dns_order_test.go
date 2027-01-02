package commands_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi"
)

// dnsCalls counts what was asked of the DNS provider, and how many guests were
// already deleted at each request.
type dnsCalls struct {
	compute      *nukeCompute
	requests     int
	deletedAtAsk int
}

func (d *dnsCalls) Do(req *http.Request) (*http.Response, error) {
	d.requests++
	d.deletedAtAsk = max(d.deletedAtAsk, len(d.compute.deleted))

	result := "[]"
	if strings.HasSuffix(req.URL.Path, "/zones") {
		result = `[{"id":"zone-1","account":{"id":"account-1"}}]`
	}

	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(`{"success":true,"result":` + result + `}`)),
	}, nil
}

// answerYes runs a nuke of a bloc that has ingress records, with "y" typed at
// the question. cloud is the provider that it runs on.
func answerYes(t *testing.T, cloud cpi.Provider, kept *keptCloud, dir string) (*dnsCalls, error) {
	t.Helper()

	// Nothing here may find a real vault.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("VAULT_ADDR", "http://127.0.0.1:1")
	t.Setenv("VAULT_TOKEN", "test-token")

	calls := &dnsCalls{compute: kept.compute}
	commands.FakeCloudflare(t, calls)

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	if _, err = writer.WriteString("y\n"); err != nil {
		t.Fatal(err)
	}

	_ = writer.Close()
	original := os.Stdin
	os.Stdin = reader

	defer func() { os.Stdin = original }()

	manager := commands.NewTeardownManager(&config.Config{
		Name: keptBloc, Provider: "pve",
		Cloudflare: &config.CloudflareConfig{APIToken: "token", Zone: "example.test"},
		Ingress:    &config.IngressConfig{Provider: config.IngressProviderTailscale},
		FQDNs:      &config.FQDNConfig{Base: "lab.example.test"},
	}, cloud, loadState(t, dir), &commands.TeardownOptions{Nuke: true, BlocName: keptBloc})

	_ = keptStdout(t, func() { err = manager.Execute(context.Background()) })

	return calls, err
}

// A node can go offline, and a backup can start, while the question waits. The
// run then stops, so the DNS has to be there still.
func TestTeardownLeavesTheDNSWhenSomethingStopsItAfterTheAnswer(t *testing.T) {
	opts := commands.TeardownOptions{Nuke: true, BlocName: keptBloc}

	t.Run("a node goes offline", func(t *testing.T) {
		_, kept, dir := newKeptManager(t, opts, true, keptBastion)

		calls, err := answerYes(t, &offlineCloud{keptCloud: kept, offline: []string{"pvenode2"}, from: 2}, kept, dir)
		if err == nil || !strings.Contains(err.Error(), "pvenode2") {
			t.Errorf("the run doesn't stop and name the node: %v", err)
		}

		if calls.requests != 0 {
			t.Errorf("%d requests were made to the DNS provider", calls.requests)
		}
	})

	t.Run("a guest gets locked", func(t *testing.T) {
		_, kept, dir := newKeptManager(t, opts, true, keptBastion)
		cloud := &lockCloud{keptCloud: kept, locks: map[string]string{keptBastion: "backup"}, from: 2, reads: map[string]int{}}

		calls, err := answerYes(t, cloud, kept, dir)
		if err == nil || !strings.Contains(err.Error(), "backup") {
			t.Errorf("the run doesn't stop for the lock: %v", err)
		}

		if calls.requests != 0 {
			t.Errorf("%d requests were made to the DNS provider", calls.requests)
		}
	})
}

func TestTeardownRemovesTheDNSBeforeItsFirstDeletion(t *testing.T) {
	_, kept, dir := newKeptManager(t, commands.TeardownOptions{Nuke: true, BlocName: keptBloc}, true, keptBastion)

	calls, err := answerYes(t, kept, kept, dir)
	if err != nil || len(kept.compute.deleted) == 0 {
		t.Fatalf("err=%v, deleted guests %v", err, kept.compute.deleted)
	}

	if calls.requests == 0 || calls.deletedAtAsk != 0 {
		t.Errorf("%d requests to the DNS provider, after %d deleted guests", calls.requests, calls.deletedAtAsk)
	}
}
