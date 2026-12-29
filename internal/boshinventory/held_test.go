package boshinventory

import (
	"encoding/json"
	"testing"
)

// askedOutput is what bosh prints with --json for a manifest it could not
// read because of why.
func askedOutput(t *testing.T, why string) string {
	t.Helper()

	b, err := json.MarshalIndent(map[string]any{
		"Tables": nil,
		"Blocks": nil,
		"Lines": []string{
			"Using environment 'https://10.0.0.6:25555' as client 'ci'",
			"Using deployment 'lab-mgmt-shield'",
			why,
			"Exit code 1",
		},
	}, "", "    ")
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

// answered is bosh's error for a director that answered with status and body.
func answered(status, body string) string {
	return "Fetching manifest:\n  Finding deployment 'lab-mgmt-shield':\n    Director responded with non-successful status code '" + status + "' response '" + body + "'"
}

// The answers are the ones that bosh 7.11.4 prints for director v284.0.0.
// Only the director's own code for a missing deployment says that it is not
// there.
func TestHeldFrom(t *testing.T) {
	t.Parallel()

	missing := `{"code":70000,"description":"Deployment 'lab-mgmt-shield' doesn't exist"}` + "\n"
	hidden := `{"code":600000,"description":"Require one of the scopes: bosh.admin, bosh.u.admin"}` + "\n"

	for name, tc := range map[string]struct {
		exit int
		out  string
		want Held
	}{
		"a missing deployment":             {1, askedOutput(t, answered("404", missing)), HeldNot},
		"after a line of genesis's own":    {1, "Using v3.2.0\n" + askedOutput(t, answered("404", missing)), HeldNot},
		"a deployment the login can't see": {1, askedOutput(t, answered("401", hidden)), HeldHidden},
		"a login the director refuses":     {1, askedOutput(t, answered("401", "Not authorized: '/deployments/lab-mgmt-shield'\n")), HeldHidden},
		"an address that is not served":    {1, askedOutput(t, answered("404", "Endpoint '/deployments/lab-mgmt-shield' not found\n")), HeldUnread},
		"another code":                     {1, askedOutput(t, answered("404", `{"code":70001,"description":"x"}`)), HeldUnread},
		"the code with another status":     {1, askedOutput(t, answered("500", missing)), HeldUnread},
		"two answers that differ":          {1, askedOutput(t, answered("404", missing)+"\n"+answered("500", "busy")), HeldUnread},
		"a director that is down":          {1, askedOutput(t, "Fetching info: Performing request GET 'https://10.0.0.6:25555/info': connect: connection refused"), HeldUnread},
		"a manifest":                       {0, `{"Tables":null,"Blocks":["name: lab-mgmt-shield\n"],"Lines":["Succeeded"]}`, HeldUnread},
		"a manifest that quotes it":        {0, askedOutput(t, answered("404", missing)), HeldUnread},
		"no output":                        {1, "", HeldUnread},
		"output that is no JSON":           {1, answered("404", missing), HeldUnread},
		"output cut short":                 {1, askedOutput(t, answered("404", missing))[:200], HeldUnread},
	} {
		if got := HeldFrom(tc.exit, []byte(tc.out)); got != tc.want {
			t.Errorf("%s reads as %d, want %d", name, got, tc.want)
		}
	}
}
