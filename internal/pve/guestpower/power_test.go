package guestpower

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/config"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/guests"
	"github.com/fivetwenty-io/ocfp-cli/internal/pve/leftover"
)

const (
	// fixtureSecret is in every answer of the fake server that must not
	// reach an error.
	fixtureSecret = "fixture-secret-never-printed"

	startID = "UPID:pve2:0000A1:0000B2:6975F0A1:qmstart:3201:ocfp@pve!cpi:"
)

// quick is a pace for a fake server.
var quick = Pace{Every: time.Millisecond, For: 200 * time.Millisecond}

// fakePVE answers each request with the next of its answers, and repeats
// the last one. A number is a status, and anything else is the data.
type fakePVE struct {
	mu      sync.Mutex
	answers map[string][]string
	got     []string
}

func (f *fakePVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	_ = r.ParseForm()

	at := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api2/json")
	f.got = append(f.got, strings.TrimSuffix(at+"?"+r.Form.Encode(), "?"))

	left := f.answers[at]
	if len(left) > 1 {
		f.answers[at] = left[1:]
	}

	w.Header().Set("Content-Type", "application/json")

	var status int
	if len(left) == 0 {
		status = http.StatusInternalServerError
	} else if _, err := fmt.Sscanf(left[0], "%d", &status); err != nil {
		_, _ = fmt.Fprintf(w, `{"data":%s}`, left[0])

		return
	}

	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"data":null,"message":%q}`, fixtureSecret)
}

func (f *fakePVE) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()

	n := 0

	for _, g := range f.got {
		if strings.HasPrefix(g, method+" ") {
			n++
		}
	}

	return n
}

func dialed(t *testing.T, url string) Client {
	t.Helper()

	g, err := leftover.Dial(&config.Config{Provider: "pve", APIEndpoint: url, AuthToken: "ocfp@pve!cpi", TokenSecret: fixtureSecret})
	if err != nil {
		t.Fatal(err)
	}

	c, ok := g.(Client)
	if !ok {
		t.Fatal("the client of Proxmox VE cannot ask for a change")
	}

	return c
}

func served(t *testing.T, answers map[string][]string) (*fakePVE, Client) {
	t.Helper()

	f := &fakePVE{answers: answers}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	return f, dialed(t, srv.URL)
}

func wantCode(t *testing.T, name string, err error, want guests.Code) {
	t.Helper()

	var e *Error
	if !errors.As(err, &e) || e.Code != want {
		t.Errorf("%s: %v, want %s", name, err, want)
	}

	if err != nil && (strings.Contains(err.Error(), fixtureSecret) || strings.Contains(err.Error(), "UPID") || strings.Contains(err.Error(), "ocfp@pve")) {
		t.Errorf("%s: the error repeats the server: %v", name, err)
	}
}

func TestRulesAllowOnlyWhatWasDecided(t *testing.T) {
	t.Parallel()

	may := map[string]bool{
		"bosh start": true, "director start": true,
		"artifacts start": true, "artifacts shutdown": true, "artifacts reboot": true,
		"bosh migrate": true, "director migrate": true, "bastion migrate": true, "artifacts migrate": true,
		"artifacts backup": true,
	}

	for _, kind := range []guests.Kind{
		guests.KindBosh, guests.KindDirector, guests.KindParker, guests.KindStemcell, guests.KindBastion, guests.KindArtifacts, "", "new",
	} {
		for _, action := range []Action{Start, Shutdown, Reboot, Migrate, Backup, "stop", "delete"} {
			name := string(kind) + " " + string(action)
			if got := Refusal(kind, action); (got == "") != may[name] {
				t.Errorf("%s: the refusal is %q", name, got)
			}
		}
	}
}

func TestOpenRefusesAnUnverifiedServer(t *testing.T) {
	t.Parallel()

	verified := config.Config{Provider: "pve", APIEndpoint: "pve.example:8006", AuthToken: "ocfp@pve!cpi", TokenSecret: fixtureSecret, VerifySSL: true}

	if _, err := Open(&verified); err != nil {
		t.Errorf("with the certificate verified: %v", err)
	}

	unverified := verified
	unverified.VerifySSL = false
	_, err := Open(&unverified)
	wantCode(t, "without verifying it", err, CodeCertificateUnverified)

	plain := verified
	plain.APIEndpoint = " HTTP://pve.example:8006"
	_, err = Open(&plain)
	wantCode(t, "without TLS", err, CodeCertificateUnverified)

	if !strings.Contains(err.Error(), "api_ca_file") {
		t.Errorf("the refusal doesn't say how to fix it: %v", err)
	}

	missing := verified
	missing.APICAFile = "/nowhere/pve-ca.pem"
	_, err = Open(&missing)
	wantCode(t, "with a CA file that is missing", err, CodeCertificateUnverified)

	if !strings.Contains(err.Error(), "/nowhere/pve-ca.pem") || !strings.Contains(err.Error(), "doesn't exist") {
		t.Errorf("the refusal doesn't say what is wrong with the file: %v", err)
	}

	if _, err := Open(nil); !errors.Is(err, leftover.ErrConfig) {
		t.Errorf("without a config: %v", err)
	}
}

// TestOpenErrorKeepsTheReasonOfAFileThatIsFineByNow repairs the CA file
// between the failed Dial and the words about it.
func TestOpenErrorKeepsTheReasonOfAFileThatIsFineByNow(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()

	file := filepath.Join(t.TempDir(), "pve-ca.pem")
	cfg := config.Config{Provider: "pve", APIEndpoint: srv.URL, AuthToken: "ocfp@pve!cpi", TokenSecret: fixtureSecret, VerifySSL: true, APICAFile: file}

	_, failed := leftover.Dial(&cfg)

	err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := leftover.Dial(&cfg); err != nil {
		t.Fatalf("the file is still unusable: %v", err)
	}

	err = openError(failed)
	wantCode(t, "with a file that was repaired", err, CodeCertificateUnverified)

	if !strings.Contains(err.Error(), file) || !strings.Contains(err.Error(), "doesn't exist") {
		t.Errorf("the refusal doesn't say what was wrong with the file: %v", err)
	}
}

func TestSendAsksOnceAndNeverForcesAGuestOff(t *testing.T) {
	t.Parallel()

	for action, want := range map[Action]string{
		Start:    "POST /nodes/pve2/qemu/3201/status/start",
		Shutdown: "POST /nodes/pve2/qemu/3201/status/shutdown?forceStop=0&timeout=180",
		Reboot:   "POST /nodes/pve2/qemu/3201/status/reboot?timeout=180",
	} {
		f, c := served(t, map[string][]string{"POST /nodes/pve2/qemu/3201/status/" + string(action): {`"` + startID + `"`}})

		id, err := Send(t.Context(), c, action, "pve2", 3201)
		if err != nil || id != startID || len(f.got) != 1 || f.got[0] != want {
			t.Errorf("%s: %q, %v, and the server got %q", action, id, err, f.got)
		}
	}
}

// TestSendTellsARefusalFromAnUnknownEnd covers what a person does next. A
// refusal can be tried again, and a request that may have arrived can't
// until somebody has looked.
func TestSendTellsARefusalFromAnUnknownEnd(t *testing.T) {
	t.Parallel()

	const at = "POST /nodes/pve2/qemu/3201/status/start"

	for name, c := range map[string]struct {
		answer string
		want   guests.Code
	}{
		"the token is refused":     {"401", guests.CodeAccessRefused},
		"a privilege is missing":   {"403", guests.CodePrivilegeMissing},
		"a parameter is refused":   {"400", CodeTaskFailed},
		"the guest is locked":      {"500", CodeTaskFailed},
		"the node is cut off":      {"595", CodeOutcomeUnknown},
		"a proxy gives up":         {"504", CodeOutcomeUnknown},
		"the answer is empty":      {"null", CodeOutcomeUnknown},
		"the answer names no work": {`"` + fixtureSecret + `"`, CodeOutcomeUnknown},
	} {
		f, client := served(t, map[string][]string{at: {c.answer}})

		_, err := Send(t.Context(), client, Start, "pve2", 3201)
		wantCode(t, name, err, c.want)

		if n := f.count(http.MethodPost); n != 1 {
			t.Errorf("%s: the request was sent %d times", name, n)
		}
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	gone := dialed(t, srv.URL)
	srv.Close()

	_, err := Send(t.Context(), gone, Start, "pve2", 3201)
	wantCode(t, "nobody listens", err, guests.CodeUnreachable)

	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = conn.Close()
		}
	}))
	defer cut.Close()

	_, err = Send(t.Context(), dialed(t, cut.URL), Start, "pve2", 3201)
	wantCode(t, "the connection breaks off", err, CodeOutcomeUnknown)
}

func TestWaitFollowsTheWorkToItsEnd(t *testing.T) {
	t.Parallel()

	const at = "GET /nodes/pve2/tasks/" + startID + "/status"

	running := `{"status":"running"}`

	for name, c := range map[string]struct {
		answers []string
		want    Ended
	}{
		"it ends well":           {[]string{running, "500", running, `{"status":"stopped","exitstatus":"OK"}`}, OK},
		"it ends with warnings":  {[]string{`{"status":"stopped","exitstatus":"WARNINGS: 2"}`}, Warnings},
		"it fails":               {[]string{running, `{"status":"stopped","exitstatus":"` + fixtureSecret + `"}`}, Failed},
		"it ends without a word": {[]string{`{"status":"stopped"}`}, Failed},
	} {
		_, client := served(t, map[string][]string{at: c.answers})

		if got, err := Wait(t.Context(), client, startID, Pace{Every: time.Millisecond, For: 10 * time.Second}); err != nil || got != c.want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}

	_, client := served(t, map[string][]string{at: {running}})
	_, err := Wait(t.Context(), client, startID, quick)
	wantCode(t, "it goes on for too long", err, CodeOutcomeUnknown)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = Wait(ctx, client, startID, Pace{Every: time.Millisecond, For: time.Hour})
	wantCode(t, "the run is stopped", err, CodeOutcomeUnknown)

	_, err = Status(t.Context(), client, "../../access/users")
	wantCode(t, "the record is no UPID", err, CodeOutcomeUnknown)
}

func TestVerifyReadsTheGuestAndNotTheWork(t *testing.T) {
	t.Parallel()

	const at = "GET /nodes/pve2/qemu/3201/status/current"

	running, stopped := `{"status":"running","uptime":2}`, `{"status":"stopped","uptime":0}`
	old := `{"status":"running","uptime":86400}`

	for name, c := range map[string]struct {
		action  Action
		answers []string
		want    guests.Code
	}{
		"started a little later":      {Start, []string{stopped, "500", running}, ""},
		"never started":               {Start, []string{stopped}, CodeTaskFailed},
		"shut down":                   {Shutdown, []string{old, stopped}, ""},
		"never shut down":             {Shutdown, []string{old}, CodeTaskFailed},
		"rebooted":                    {Reboot, []string{old, running}, ""},
		"running and never rebooted":  {Reboot, []string{old}, CodeTaskFailed},
		"shut down and never started": {Reboot, []string{stopped}, CodeTaskFailed},
		"not readable afterward":      {Start, []string{"500"}, CodeOutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pace := Pace{Every: time.Millisecond, For: 10 * time.Second}
			if c.want != "" {
				pace = quick
			}

			_, client := served(t, map[string][]string{at: c.answers})

			err := Verify(t.Context(), client, c.action, "pve2", 3201, time.Now(), pace)
			if c.want != "" {
				wantCode(t, name, err, c.want)
			} else if err != nil {
				t.Error(err)
			}
		})
	}
}

// TestSendMoveAsksOnceAndCopiesNoDisk holds the request to the target and to
// whether the guest runs.
func TestSendMoveAsksOnceAndCopiesNoDisk(t *testing.T) {
	t.Parallel()

	const at = "POST /nodes/pve2/qemu/3201/migrate"

	id := strings.Replace(startID, "qmstart", "qmigrate", 1)

	for runs, want := range map[bool]string{true: at + "?online=1&target=pve4", false: at + "?target=pve4"} {
		f, c := served(t, map[string][]string{at: {`"` + id + `"`}})

		got, err := SendMove(t.Context(), c, "pve2", 3201, "pve4", runs)
		if err != nil || got != id || len(f.got) != 1 || f.got[0] != want {
			t.Errorf("running %t: %q, %v, and the server got %q", runs, got, err, f.got)
		}
	}

	_, c := served(t, map[string][]string{at: {"403"}})

	_, err := SendMove(t.Context(), c, "pve2", 3201, "pve4", true)
	wantCode(t, "a privilege is missing", err, guests.CodePrivilegeMissing)

	if !strings.Contains(err.Error(), "VM.Migrate") {
		t.Errorf("the refusal names another privilege: %v", err)
	}

	f, c := served(t, map[string][]string{at: {"504"}})

	_, err = SendMove(t.Context(), c, "pve2", 3201, "pve4", true)
	wantCode(t, "a proxy gives up", err, CodeOutcomeUnknown)

	if n := f.count(http.MethodPost); n != 1 {
		t.Errorf("the request was sent %d times", n)
	}
}

// TestSendBackupAsksOnceAndRemovesNothing holds the request to what it may
// carry. Without remove=0, Proxmox VE deletes older backups by the storage's
// own rules.
func TestSendBackupAsksOnceAndRemovesNothing(t *testing.T) {
	t.Parallel()

	const (
		at   = "POST /nodes/pve2/vzdump"
		want = at + "?compress=zstd&lockwait=1&mode=snapshot&notes-template=a+note&remove=0&storage=pbs&vmid=101"
	)

	id := strings.Replace(startID, "qmstart:3201", "vzdump:101", 1)
	f, c := served(t, map[string][]string{at: {`"` + id + `"`}})

	got, err := SendBackup(t.Context(), c, "pve2", 101, "pbs", "a note")
	if err != nil || got != id || len(f.got) != 1 || f.got[0] != want {
		t.Errorf("%q, %v, and the server got %q", got, err, f.got)
	}

	_, c = served(t, map[string][]string{at: {"403"}})

	_, err = SendBackup(t.Context(), c, "pve2", 101, "pbs", "a note")
	wantCode(t, "a privilege is missing", err, guests.CodePrivilegeMissing)

	if !strings.Contains(err.Error(), "VM.Backup") || !strings.Contains(err.Error(), "Datastore.AllocateSpace") {
		t.Errorf("the refusal names other privileges: %v", err)
	}

	f, c = served(t, map[string][]string{at: {"504"}})

	_, err = SendBackup(t.Context(), c, "pve2", 101, "pbs", "a note")
	wantCode(t, "a proxy gives up", err, CodeOutcomeUnknown)

	if n := f.count(http.MethodPost); n != 1 {
		t.Errorf("the request was sent %d times", n)
	}
}

// TestBegunEndsAsSoonAsTheWorkIsSeen holds that it doesn't wait for the end.
func TestBegunEndsAsSoonAsTheWorkIsSeen(t *testing.T) {
	t.Parallel()

	const at = "GET /nodes/pve2/tasks/" + startID + "/status"

	for name, c := range map[string]struct {
		answers []string
		want    Ended
		reads   int
	}{
		"it runs":                 {[]string{`{"status":"running"}`}, Running, 1},
		"it ended":                {[]string{`{"status":"stopped","exitstatus":"OK"}`}, OK, 1},
		"it failed":               {[]string{`{"status":"stopped","exitstatus":"` + fixtureSecret + `"}`}, Failed, 1},
		"one read fails":          {[]string{"500", `{"status":"running"}`}, Running, 2},
		"no read ever succeeds":   {[]string{"500"}, "", 0},
		"no answer is ever known": {[]string{`{"status":"odd"}`}, "", 0},
	} {
		f, client := served(t, map[string][]string{at: c.answers})

		got, err := Begun(t.Context(), client, startID, quick)
		if got != c.want || (err != nil) != (c.want == "") || c.reads > 0 && f.count(http.MethodGet) != c.reads {
			t.Errorf("%s: %q, %v after %d reads", name, got, err, f.count(http.MethodGet))
		}

		if c.want == "" {
			wantCode(t, name, err, CodeOutcomeUnknown)
		}
	}
}

func TestVerifyMoveLooksOnTheTarget(t *testing.T) {
	t.Parallel()

	const at = "GET /nodes/pve4/qemu/3201/status/current"

	running, moving := `{"status":"running"}`, `{"status":"running","lock":"migrate"}`

	for name, c := range map[string]struct {
		answers []string
		want    guests.Code
	}{
		"it arrives a little later": {[]string{"500", moving, running}, ""},
		"it stays locked":           {[]string{moving}, CodeTaskFailed},
		"it arrives stopped":        {[]string{`{"status":"stopped"}`}, CodeTaskFailed},
		"it never arrives":          {[]string{"500"}, CodeOutcomeUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			pace := Pace{Every: time.Millisecond, For: 10 * time.Second}
			if c.want != "" {
				pace = quick
			}

			_, client := served(t, map[string][]string{at: c.answers})

			err := VerifyMove(t.Context(), client, "pve4", 3201, guests.StateRunning, pace)
			if c.want != "" {
				wantCode(t, name, err, c.want)
			} else if err != nil {
				t.Error(err)
			}
		})
	}
}
