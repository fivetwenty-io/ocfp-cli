//go:build unix

package jobexec

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vaultboot"
)

// decommissionFake is a migrated bloc whose unseal shares were handed off,
// with the inception vault answering on the loopback address its target
// names, and a stop that records each call and stops it answering.
type decommissionFake struct {
	*migrateFake

	v       inceptionDecommission
	stops   []string
	stopErr error

	// bootEnabled is whether the boot unit is enabled, bootCalls the bloc
	// of each call to disable it, and bootErr what such a call fails with.
	bootEnabled bool
	bootCalls   []string
	bootErr     error

	// stubborn keeps the inception vault answering after a stop.
	stubborn bool
}

// decommissionSteps are the step records of a decommission that runs
// every step.
var decommissionSteps = []string{
	"step_started render", "step_finished render succeeded",
	"step_started preflight", "step_finished preflight succeeded",
	"step_started verify", "step_finished verify succeeded",
	"step_started gate", "step_finished gate succeeded",
	"step_started stop", "step_finished stop succeeded",
}

// decommissionFailedAt is the step records of a decommission that fails
// at step.
func decommissionFailedAt(step string) []string {
	var out []string

	for i := 0; i < len(decommissionSteps); i += 2 {
		name := strings.TrimPrefix(decommissionSteps[i], "step_started ")
		if name == step {
			return append(out, decommissionSteps[i], "step_finished "+step+" failed")
		}

		out = append(out, decommissionSteps[i], decommissionSteps[i+1])
	}

	return out
}

func decommissionFakeWith(t *testing.T) *decommissionFake {
	t.Helper()

	f := &decommissionFake{migrateFake: migrateFakeWith(t), bootEnabled: true}

	code, recs, _ := runMigrate(t, f.migrateFake)
	if code != 0 || !slices.Equal(recs.steps(), migrateStepsAll) {
		t.Fatalf("migrate = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	f.mu.Lock()
	f.answering = append(f.answering, "127.0.0.1")
	f.mu.Unlock()

	f.v = inceptionDecommission{
		vaultMigrate: f.migrateFake.v,
		stop: func(_ context.Context, bloc string) error {
			f.mu.Lock()
			defer f.mu.Unlock()

			f.stops = append(f.stops, bloc)

			if f.stopErr != nil {
				return f.stopErr
			}

			if !f.stubborn {
				f.answering = slices.DeleteFunc(f.answering, func(a string) bool { return a == "127.0.0.1" })
			}

			return nil
		},
		disableBoot: func(_ context.Context, bloc string) (bool, error) {
			f.bootCalls = append(f.bootCalls, bloc)

			if f.bootErr != nil {
				return false, f.bootErr
			}

			was := f.bootEnabled
			f.bootEnabled = false

			return was, nil
		},
	}

	return f
}

// startAgain is the inception vault started by hand from its kept data.
func (f *decommissionFake) startAgain() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.answering = append(f.answering, "127.0.0.1")
}

func runDecommission(t *testing.T, f *decommissionFake) (int, mgmtRecords, []byte) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for {
		j, buf := newTestJob(t)

		code, err := f.v.decommission(t.Context(), j)
		if err != nil {
			t.Fatalf("decommission = %d, %v", code, err)
		}

		recs := mgmtRecordsOf(t, buf)

		// A child that a parallel test forks can hold the lock's
		// descriptor for a moment, as rerunMigrate explains.
		if refusedWith(recs) != codeDecommissionBusy || !bytes.Contains(buf.Bytes(), []byte("holds the lock of")) || time.Now().After(deadline) {
			return code, recs, buf.Bytes()
		}

		time.Sleep(50 * time.Millisecond)
	}
}

func decommissionRecordOf(t *testing.T, f *decommissionFake) (*decommissionRecord, bool) {
	t.Helper()

	found, err := filepath.Glob(filepath.Join(f.state, "vault", "*", decommissionRecordName))
	must(t, err)

	if len(found) == 0 {
		return nil, false
	}

	r, err := readDecommissionRecord(found[0])
	must(t, err)

	return r, true
}

func TestVaultInceptionDecommissionIsRegistered(t *testing.T) {
	t.Parallel()

	v, ok := verbs[verbVaultInceptionDecommission]
	if !ok || v.cancelBudget != 90*time.Second || v.run == nil {
		t.Errorf("%s is registered %v with %+v", verbVaultInceptionDecommission, ok, v)
	}

	h := hostInceptionDecommission()
	if h.stop == nil || h.disableBoot == nil || h.seal == nil || h.targets == nil || h.recorded == nil || h.firstTarget == nil || h.inputs == nil || h.probe == nil {
		t.Error("the host verb lacks a part")
	}
}

func TestVaultInceptionDecommissionStopsTheInceptionVaultAndKeepsItsData(t *testing.T) {
	t.Parallel()

	f := decommissionFakeWith(t)
	before := len(f.from.writes())

	code, recs, raw := runDecommission(t, f)
	if code != 0 || !slices.Equal(recs.steps(), decommissionSteps) {
		t.Fatalf("decommission = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	if !slices.Equal(f.stops, []string{testBlocBloc}) {
		t.Errorf("stops = %v", f.stops)
	}

	if got := f.from.writes(); len(got) != before {
		t.Errorf("the inception vault was written: %v", got)
	}

	r, ok := decommissionRecordOf(t, f)
	if !ok || r.StoppedAt == "" || r.Matched == 0 {
		t.Errorf("the decommission record is %+v, %v", r, ok)
	}

	wantProgress(t, recs, "preflight", "handoff=recorded")
	wantProgress(t, recs, "preflight", "inception=running")
	wantProgress(t, recs, "verify", "missing=0")
	wantProgress(t, recs, "stop", "data=kept")
	wantNoSecret(t, "the job's records", raw, false)
}

// Bastion init reads the record with its own command, and leaves the vault
// down when it finds it.
func TestVaultInceptionDecommissionLeavesTheRecordInitReads(t *testing.T) {
	t.Parallel()

	f := decommissionFakeWith(t)

	command, err := vaultboot.RetireRecordCommand(testBlocBloc)
	must(t, err)

	read := func() vaultboot.RetireRecord {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", command)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "OCFP_HOME=" + f.state}

		out, err := cmd.Output()
		must(t, err)

		r, err := vaultboot.ParseRetireRecord(string(out))
		must(t, err)

		return r
	}

	if r := read(); r.Retired {
		t.Errorf("before the decommission, init reads %+v", r)
	}

	if code, recs, _ := runDecommission(t, f); code != 0 {
		t.Fatalf("decommission = %d with logs %v", code, recs.logs)
	}

	want, _ := decommissionRecordOf(t, f)
	if r := read(); !r.Retired || r.StoppedAt != want.StoppedAt {
		t.Errorf("after the decommission, init reads %+v, want %s", r, want.StoppedAt)
	}
}

func TestVaultInceptionDecommissionRerunStopsNothingAgain(t *testing.T) {
	t.Parallel()

	f := decommissionFakeWith(t)

	if code, recs, _ := runDecommission(t, f); code != 0 {
		t.Fatalf("decommission = %d with logs %v", code, recs.logs)
	}

	code, recs, _ := runDecommission(t, f)
	if code != 0 || !slices.Equal(recs.steps(), decommissionSteps) {
		t.Fatalf("rerun = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
	}

	if len(f.stops) != 1 {
		t.Errorf("stops = %v", f.stops)
	}

	wantProgress(t, recs, "preflight", "inception=stopped")
}

func TestVaultInceptionDecommissionDisablesTheBootUnit(t *testing.T) {
	t.Parallel()

	f := decommissionFakeWith(t)

	if code, recs, _ := runDecommission(t, f); code != 0 {
		t.Fatalf("decommission = %d with logs %v", code, recs.logs)
	}

	if f.bootEnabled || !slices.Equal(f.bootCalls, []string{testBlocBloc}) {
		t.Errorf("the boot unit is enabled %v after the calls %v", f.bootEnabled, f.bootCalls)
	}
}

// A vault that was retired while its boot unit was left enabled is fixed by
// a second retire, which stops nothing and rewrites no record.
func TestVaultInceptionDecommissionRerunDisablesABootUnitLeftEnabled(t *testing.T) {
	t.Parallel()

	f := decommissionFakeWith(t)

	if code, recs, _ := runDecommission(t, f); code != 0 {
		t.Fatalf("decommission = %d with logs %v", code, recs.logs)
	}

	first, _ := decommissionRecordOf(t, f)
	f.bootEnabled = true

	for range 2 {
		code, recs, _ := runDecommission(t, f)
		if code != 0 || !slices.Equal(recs.steps(), decommissionSteps) {
			t.Fatalf("rerun = %d with steps %v and logs %v", code, recs.steps(), recs.logs)
		}
	}

	if f.bootEnabled || len(f.stops) != 1 {
		t.Errorf("the boot unit is enabled %v, and the stops are %v", f.bootEnabled, f.stops)
	}

	if again, _ := decommissionRecordOf(t, f); again == nil || *again != *first {
		t.Errorf("the record went from %+v to %+v", first, again)
	}
}

// A boot unit that stays enabled fails the step, but the record of the stop
// is kept, so a rerun disables the unit and does not refuse a vault it finds
// down.
func TestVaultInceptionDecommissionFinishesAFailedDisableOnARerun(t *testing.T) {
	t.Parallel()

	f := decommissionFakeWith(t)
	f.bootErr = errors.New("sudo wants a password")

	for run := range 2 {
		code, recs, _ := runDecommission(t, f)
		if code == 0 || !slices.Equal(recs.steps(), decommissionFailedAt("stop")) || refusedWith(recs) != codeDecommissionStopFailed {
			t.Fatalf("run %d = %d with steps %v, code %q, and logs %v", run, code, recs.steps(), refusedWith(recs), recs.logs)
		}

		if r, ok := decommissionRecordOf(t, f); !ok || r.StoppedAt == "" {
			t.Fatalf("run %d left the record %+v, %v", run, r, ok)
		}
	}

	f.bootErr = nil

	code, recs, _ := runDecommission(t, f)
	if code != 0 || f.bootEnabled || len(f.stops) != 1 {
		t.Errorf("rerun = %d with the boot unit enabled %v, stops %v, and logs %v", code, f.bootEnabled, f.stops, recs.logs)
	}
}

// A retired vault that was started again by hand is retired again.
func TestVaultInceptionDecommissionRetiresAVaultStartedAgainByHand(t *testing.T) {
	t.Parallel()

	f := decommissionFakeWith(t)

	if code, recs, _ := runDecommission(t, f); code != 0 {
		t.Fatalf("decommission = %d with logs %v", code, recs.logs)
	}

	f.startAgain()

	code, recs, _ := runDecommission(t, f)
	if code != 0 || len(f.stops) != 2 || f.bootEnabled {
		t.Errorf("rerun = %d with stops %v, the boot unit enabled %v, and logs %v", code, f.stops, f.bootEnabled, recs.logs)
	}
}

func TestVaultInceptionDecommissionAllowsValuesChangedSinceTheMove(t *testing.T) {
	t.Parallel()

	f := decommissionFakeWith(t)
	must(t, f.to.Set("secret/ocfp/lab/y/mgmt/cf/admin", "password", "rotated-after-the-move"))

	code, recs, _ := runDecommission(t, f)
	if code != 0 {
		t.Fatalf("decommission = %d with logs %v", code, recs.logs)
	}

	wantProgress(t, recs, "verify", "differing=1")

	if r, _ := decommissionRecordOf(t, f); r == nil || r.Differing != 1 {
		t.Errorf("the decommission record is %+v", r)
	}
}

func TestVaultInceptionDecommissionRefusals(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, step, code string
		arrange          func(t *testing.T, f *decommissionFake)
	}{
		{
			name: "no handoff recorded", step: "preflight", code: codeSealSharesNotHandedOff,
			arrange: func(t *testing.T, f *decommissionFake) {
				t.Helper()

				found, err := filepath.Glob(filepath.Join(f.state, "vault", "*", migrateHandoffMarkerName))
				must(t, err)
				must(t, os.Remove(found[0]))
			},
		},
		{
			name: "a sealed share gone from the mgmt vault", step: "preflight", code: codeSealSharesNotHandedOff,
			arrange: func(t *testing.T, f *decommissionFake) {
				t.Helper()

				must(t, f.to.Set(testVaultSecrets+"/vault/seal/handoff", "share2", ""))
			},
		},
		{
			name: "a mgmt node sealed", step: "preflight", code: codeDecommissionSealed,
			arrange: func(_ *testing.T, f *decommissionFake) {
				f.mu.Lock()
				defer f.mu.Unlock()

				f.seals["192.0.2.11:443"] = sealState{Initialized: true, Sealed: true}
			},
		},
		{
			name: "the inception vault down with no record", step: "preflight", code: codeDecommissionInceptionDown,
			arrange: func(_ *testing.T, f *decommissionFake) {
				f.mu.Lock()
				defer f.mu.Unlock()

				f.answering = slices.DeleteFunc(f.answering, func(a string) bool { return a == "127.0.0.1" })
			},
		},
		{
			name: "a key written to the inception vault after the move", step: "verify", code: codeDecommissionMismatch,
			arrange: func(t *testing.T, f *decommissionFake) {
				t.Helper()

				must(t, f.from.Set("secret/ocfp/lab/y/mgmt/cf/late", "token", "written-late"))
			},
		},
		{
			name: "nothing listed in the inception vault", step: "verify", code: codeDecommissionVerifyFailed,
			arrange: func(_ *testing.T, f *decommissionFake) {
				f.targets.vaults[testInceptionTarget] = newTestKV(map[string]map[string]any{})
			},
		},
		{
			name: "the marker not recorded", step: "gate", code: codeDecommissionGateFailed,
			arrange: func(_ *testing.T, f *decommissionFake) { f.marker = false },
		},
		{
			name: "the stop fails", step: "stop", code: codeDecommissionStopFailed,
			arrange: func(_ *testing.T, f *decommissionFake) { f.stopErr = errors.New("tmux is missing") },
		},
		{
			name: "the vault still answers after the stop", step: "stop", code: codeDecommissionStopFailed,
			arrange: func(_ *testing.T, f *decommissionFake) { f.stubborn = true },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := decommissionFakeWith(t)
			tc.arrange(t, f)

			code, recs, raw := runDecommission(t, f)
			if code == 0 || !slices.Equal(recs.steps(), decommissionFailedAt(tc.step)) || refusedWith(recs) != tc.code {
				t.Fatalf("decommission = %d with steps %v, code %q, and logs %v", code, recs.steps(), refusedWith(recs), recs.logs)
			}

			if tc.step != "stop" && len(f.stops) != 0 {
				t.Errorf("the inception vault was stopped: %v", f.stops)
			}

			if len(f.bootCalls) != 0 || !f.bootEnabled {
				t.Errorf("a refused decommission touched the boot unit: %v", f.bootCalls)
			}

			if _, ok := decommissionRecordOf(t, f); ok {
				t.Error("a refused decommission wrote its record")
			}

			wantNoSecret(t, "the job's records", raw, false)
		})
	}
}

func TestListenAddrReadsHTTPAndHTTPSTargets(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]string{
		"https://127.0.0.1:8200": "127.0.0.1:8200",
		"http://127.0.0.1:8201":  "127.0.0.1:8201",
		"https://vault.example":  "vault.example:443",
		"http://vault.example":   "vault.example:80",
		"ftp://vault.example":    "",
		"not a url":              "",
	} {
		got, err := listenAddr(raw)
		if got != want || (want == "") != (err != nil) {
			t.Errorf("listenAddr(%q) = %q, %v", raw, got, err)
		}
	}
}
