package commands_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/commands"
	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/cpi/aws"
	"github.com/fivetwenty-io/ocfp-cli/internal/state"
)

// A guest that EC2 no longer knows is one that is already deleted, so its
// record goes. After every other refusal the guest may still be there, and its
// record stays.
func TestTeardownDropsOnlyTheRecordOfAGuestEC2DoesNotKnow(t *testing.T) {
	const bloc, guest = "gone-bloc", "i-0123456789abcdef0"

	for name, tc := range map[string]struct {
		status int
		code   string
		gone   bool
	}{
		"an instance that is gone": {status: http.StatusBadRequest, code: "InvalidInstanceID.NotFound", gone: true},
		"access denied":            {status: http.StatusForbidden, code: "UnauthorizedOperation"},
		"throttling":               {status: http.StatusServiceUnavailable, code: "RequestLimitExceeded"},
		"a malformed instance ID":  {status: http.StatusBadRequest, code: "InvalidInstanceID.Malformed"},
		"a server error":           {status: http.StatusInternalServerError, code: "InternalError"},
		"a timeout":                {},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)

				if tc.code == "" {
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
					}

					return
				}

				w.Header().Set("Content-Type", "text/xml")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("<Response><Errors><Error><Code>" + tc.code +
					"</Code><Message>refused</Message></Error></Errors><RequestID>r1</RequestID></Response>"))
			}))
			t.Cleanup(server.Close)
			t.Setenv("AWS_CONFIG_FILE", os.DevNull)
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)

			provider, err := aws.NewClient(&aws.Config{
				Region: "us-east-1", EC2Endpoint: server.URL, MaxRetries: 1,
				AccessKeyID: "test-key-id", SecretAccessKey: "test-secret",
			})
			if err != nil {
				t.Fatal(err)
			}

			dir := t.TempDir()

			records, err := state.NewManager(dir)
			if err != nil {
				t.Fatal(err)
			}

			if _, err = records.Load(bloc); err != nil {
				t.Fatal(err)
			}

			if err = records.AddResource(&state.Resource{Type: "compute_instance", Name: bloc + "-bastion", ID: guest}); err != nil {
				t.Fatal(err)
			}

			if err = records.Save(); err != nil {
				t.Fatal(err)
			}

			manager := commands.NewTeardownManager(&config.Config{Name: bloc, Provider: "aws"}, provider, records,
				&commands.TeardownOptions{BlocName: bloc})

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}

			_, _ = writer.WriteString("y\n")
			_ = writer.Close()
			original := os.Stdin
			os.Stdin = reader

			defer func() { os.Stdin = original }()

			var runErr error

			_ = keptStdout(t, func() { runErr = manager.Execute(ctx) })

			if requests.Load() == 0 {
				t.Fatalf("EC2 was never asked: %v", runErr)
			}

			after, err := state.NewManager(dir)
			if err != nil {
				t.Fatal(err)
			}

			loaded, err := after.Load(bloc)
			if err != nil {
				t.Fatal(err)
			}

			if left := len(loaded.Resources); tc.gone != (left == 0) {
				t.Errorf("records left %d, gone %v, run error %v", left, tc.gone, runErr)
			}

			if tc.gone && runErr != nil {
				t.Errorf("err=%v", runErr)
			}
		})
	}
}
