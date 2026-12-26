package jobexec

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

// TestSignedRequestBytes pins the bytes of a job request as it is signed and
// sent. A requester and a bastion of different builds must agree on every one
// of them, so a change that moves or rewrites the request types must leave
// them as they are.
func TestSignedRequestBytes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		req  Request
		want string
	}{
		{
			name: "every field",
			req: Request{
				WireContract: 7, Action: ActionRun, JobID: "job-1", Verb: "noop",
				InstallationID: "inst-1", InstanceID: "node-1", Epoch: 3, Org: "org-1", Bloc: "bloc-1",
				Env:         map[string]string{"B": "a<b&c>d", "A": "one"},
				Interactive: true,
				IssuedAt:    time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC),
			},
			want: `{"wireContract":7,"action":"run","jobId":"job-1","verb":"noop",` +
				`"installationId":"inst-1","instanceId":"node-1","epoch":3,"org":"org-1","bloc":"bloc-1",` +
				`"env":{"A":"one","B":"a\u003cb\u0026c\u003ed"},"interactive":true,` +
				`"issuedAt":"2026-01-02T03:04:05.000000006Z"}`,
		},
		{
			name: "cancel",
			req:  Request{Action: ActionCancel},
			want: `{"wireContract":0,"action":"cancel","jobId":"","verb":"",` +
				`"installationId":"","instanceId":"","epoch":0,"org":"","bloc":"",` +
				`"issuedAt":"0001-01-01T00:00:00Z"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			payload := mustMarshal(t, tc.req)
			if string(payload) != tc.want {
				t.Fatalf("payload\n got %s\nwant %s", payload, tc.want)
			}

			signed := string(RequestSigningBytes(payload))
			if want := "ocfp-job-request-v1\n" + tc.want; signed != want {
				t.Errorf("signing bytes\n got %q\nwant %q", signed, want)
			}

			line, err := json.Marshal(SignedRequest{Format: RequestFormatV1, Payload: payload, Signature: []byte{1, 2, 3}})
			if err != nil {
				t.Fatal(err)
			}

			want := `{"format":1,"payload":"` + base64.StdEncoding.EncodeToString([]byte(tc.want)) + `","signature":"AQID"}`
			if string(line) != want {
				t.Errorf("request line\n got %s\nwant %s", line, want)
			}
		})
	}
}

// TestActionNames pins the action strings that a signed payload carries.
func TestActionNames(t *testing.T) {
	t.Parallel()

	for got, want := range map[string]string{
		ActionRun: "run", ActionCancel: "cancel", ActionAttach: "attach",
		ActionWireContract: "wire-contract",
	} {
		if got != want {
			t.Errorf("action %q, want %q", got, want)
		}
	}
}
