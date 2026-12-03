package jobexec

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
)

// testRecords is a bloc vault that holds Genesis's deploy records, by
// path, and fails every read when err is set.
type testRecords struct {
	paths map[string]map[string]any
	err   error
}

func (v testRecords) List(p string) ([]string, error) {
	if v.err != nil {
		return nil, v.err
	}

	var names []string

	prefix := strings.TrimSuffix(p, "/") + "/"
	for k := range v.paths {
		if rest, ok := strings.CutPrefix(k, prefix); ok && !strings.Contains(rest, "/") {
			names = append(names, rest)
		}
	}

	return names, nil
}

func (v testRecords) GetAll(p string) (map[string]any, error) {
	if v.err != nil {
		return nil, v.err
	}

	data, ok := v.paths[p]
	if !ok {
		return nil, fmt.Errorf("nothing at %s", p)
	}

	return data, nil
}

// testRecordsPath is where Genesis keeps the deploy records of the test's
// env.
const testRecordsPath = "secret/exodus/" + testMgmtEnv + "/bosh/deployments"

// testArtifacts is Genesis's encoding of a deploy's artifacts: a gzipped
// tar of files, base64 encoded in lines, split into chunks of size bytes.
func testArtifacts(t *testing.T, files map[string]string, when time.Time, size int) []string {
	t.Helper()

	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)

	for name, data := range files {
		must(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: when, Typeflag: tar.TypeReg}))

		_, err := tw.Write([]byte(data))
		must(t, err)
	}

	must(t, tw.Close())
	must(t, zw.Close())

	enc := base64.StdEncoding.EncodeToString(buf.Bytes())

	var lines strings.Builder
	for len(enc) > 76 {
		lines.WriteString(enc[:76] + "\n")
		enc = enc[76:]
	}

	lines.WriteString(enc + "\n")

	blob := lines.String()

	var chunks []string
	for len(blob) > size {
		chunks = append(chunks, blob[:size])
		blob = blob[size:]
	}

	return append(chunks, blob)
}

// record is one of Genesis's deploy records.
func record(t *testing.T, action string, files map[string]string, when time.Time, size int) map[string]any {
	t.Helper()

	r := map[string]any{"__flattened__": "1", "action": action, "result": "success"}
	for i, c := range testArtifacts(t, files, when, size) {
		r[fmt.Sprintf("artifacts[%d]", i)] = c
	}

	return r
}

// The deploy's create-env succeeded and Genesis, which keeps its manifests
// in vault, put the state only in the deploy's record there. The director
// answers, and the run deploys from that state rather than refusing.
func TestPreflightFindsTheStateGenesisKeptInVault(t *testing.T) {
	t.Parallel()

	when := time.Now().Add(-time.Minute).Truncate(time.Second)
	p, _ := preflightAt(t, mgmtDirectorPort)
	p.records = testRecords{paths: map[string]map[string]any{
		testRecordsPath + "/20261203165641": record(t, "deploy", map[string]string{testMgmtEnv + "-state.json": `{"old":true}`}, when.Add(-time.Hour), 1<<20),
		testRecordsPath + "/20261203180024": record(t, "deploy", map[string]string{
			testMgmtEnv + "-state.json": `{"current_vm_cid":"vm-1"}`, testMgmtEnv + ".yml": "manifest", "secrets.json": "{}",
		}, when, 64),
	}}
	put(t, filepath.Join(p.paths.state, "attempt-1", testMgmtEnv+"-state.json"), "older", 2*time.Hour)

	plan, err := p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if plan.resume || len(plan.deployArgs) != 0 {
		t.Errorf("plan = %+v, want a deploy that leaves the state to Genesis", plan)
	}

	// A rescue newer than the state Genesis kept is still the start.
	put(t, filepath.Join(p.paths.state, "attempt-2", testMgmtEnv+"-state.json"), "newer", 0)

	plan, err = p.plan(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(p.paths.state, "attempt-2", testMgmtEnv+"-state.json")
	if !slices.Equal(plan.deployArgs, []string{"--STATE-FILE-PATH", want}) {
		t.Errorf("deploy args %q, want the newer rescue", plan.deployArgs)
	}
}

// Records that hold no create-env state, or that are not deploys, leave a
// director that answers with no state.
func TestPreflightRefusesADirectorWhoseRecordsHoldNoState(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t, mgmtDirectorPort)
	p.records = testRecords{paths: map[string]map[string]any{
		testRecordsPath + "/20261203161944": record(t, "deploy", map[string]string{testMgmtEnv + "-output.log": "log", testMgmtEnv + "-state.json": ""}, time.Now(), 1<<20),
		testRecordsPath + "/20261203170000": record(t, "terminate", map[string]string{testMgmtEnv + "-state.json": "{}"}, time.Now(), 1<<20),
	}}

	_, err := p.plan(t.Context())
	wantMgmtRefusal(t, err, mgmtenv.CodeStateLost)

	if r := (*mgmtenv.Refusal)(nil); errors.As(err, &r) && !strings.Contains(r.Reason, "deploy records") {
		t.Errorf("the refusal %q does not say it searched the deploy records", r.Reason)
	}
}

// A vault that cannot be read is no proof that the state is lost.
func TestPreflightFailsWhenTheRecordsCannotBeRead(t *testing.T) {
	t.Parallel()

	p, _ := preflightAt(t, mgmtDirectorPort)
	p.records = testRecords{err: errors.New("connection refused")}

	_, err := p.plan(t.Context())

	var r *mgmtenv.Refusal
	if err == nil || errors.As(err, &r) {
		t.Fatalf("err = %v, want a failure that is no refusal", err)
	}

	if !strings.Contains(err.Error(), "deploy records of "+testMgmtEnv) {
		t.Errorf("err = %v", err)
	}
}
