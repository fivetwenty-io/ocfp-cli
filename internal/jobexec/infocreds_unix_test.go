//go:build unix

package jobexec

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fivetwenty-io/ocfp-cli/internal/blocenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// testInfoPassword is the director's admin password that a kit's info
// hook prints, which no job's output may ever hold.
const testInfoPassword = "Zq7Lm2Xv9Rt4Wk8Np3Hs6Jd1"

// testInfoCredentials is the shell that prints a credentials section the
// way a kit's info hook does, on both of genesis's streams. A file
// info-fatal under GENESIS_FAKE_OUT makes it fail after it printed them.
const testInfoCredentials = `echo "BOSH Director credentials"
	echo "       url: https://192.0.2.64:25555"
	echo "  username: admin"
	echo "  password: ` + testInfoPassword + `"
	echo "credhub password: ` + testInfoPassword + `" >&2
	echo "` + testInfoPassword + `"
	if [ -f "$out/info-fatal" ]; then echo "[FATAL] the info hook could not read the exodus" >&2; exit 4; fi`

// wantNoInfoPassword fails the test when any record of the job holds the
// password that genesis info printed.
func wantNoInfoPassword(t *testing.T, got mgmtRecords) {
	t.Helper()

	for _, l := range got.logs {
		if strings.Contains(l, testInfoPassword) {
			t.Errorf("the job's log holds the admin password: %q", l)
		}
	}

	for _, e := range got.events {
		if strings.Contains(e.Message, testInfoPassword) {
			t.Errorf("an event holds the admin password: %q", e.Message)
		}
	}
}

func TestMgmtGateKeepsInfoCredentialsOutOfTheJob(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)

	code, got := runMgmt(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantNoInfoPassword(t, got)

	if !slices.Contains(f.calls(t), "info") {
		t.Error("the gate no longer checks genesis info")
	}
}

func TestMgmtGateNamesInfosFatalLinesButNoCredential(t *testing.T) {
	t.Parallel()

	f := mgmtCreateWith(t)
	f.touch(t, "info-fatal")

	code, got := runMgmt(t, f)
	wantRefused(t, code, got, mgmtStepGate, mgmtenv.CodeGateFailed)
	wantNoInfoPassword(t, got)

	if msg := got.finished(mgmtStepGate).Message; !strings.Contains(msg, "the info hook could not read the exodus") {
		t.Errorf("the refusal %q does not give genesis's FATAL line", msg)
	}
}

func TestOCFGateKeepsInfoCredentialsOutOfTheJob(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)

	code, got := runOCF(t, f)
	if code != 0 {
		t.Fatalf("exit code %d: %q", code, got.logs)
	}

	wantNoInfoPassword(t, got)

	if !slices.Contains(f.calls(t), "info") {
		t.Error("the gate no longer checks genesis info")
	}
}

func TestOCFGateNamesInfosFatalLinesButNoCredential(t *testing.T) {
	t.Parallel()

	f := ocfFakeWith(t)
	f.write(t, "info-fatal", "")

	code, got := runOCF(t, f)
	wantRefused(t, code, got, blocStepGate, blocenv.CodeOCFGateFailed)
	wantNoInfoPassword(t, got)

	if msg := got.finished(blocStepGate).Message; !strings.Contains(msg, "the info hook could not read the exodus") {
		t.Errorf("the refusal %q does not give genesis's FATAL line", msg)
	}

	if _, err := os.Stat(filepath.Join(f.state, "ocf", testBlocBloc+"-ocf", "gate-passed")); err == nil {
		t.Error("a failed gate wrote the marker")
	}
}
