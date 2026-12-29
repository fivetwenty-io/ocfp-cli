//go:build unix

package jobexec

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// Where the test's mgmt vault keeps its shares and its deployment record,
// and where a sweep at the fake's time moves them.
const (
	recTime        = "20261209T100000Z"
	recShares      = testVaultSecrets + "/vault/seal/keys"
	recHandoff     = testVaultSecrets + "/vault/seal/handoff"
	recRecord      = "secret/exodus/" + testBlocBloc + "-mgmt/openbao"
	recSharesTo    = testVaultSecrets + "/vault/seal/retired/" + recTime + "/keys"
	recHandoffTo   = testVaultSecrets + "/vault/seal/retired/" + recTime + "/handoff"
	recRecordTo    = recRecord + "/retired/" + recTime
	recMark        = "marker-Qf7Lw2Zt"
	recSafeVersion = "safe-version"
)

// recTargets are safe targets whose inception vault is a real client on an
// HTTP vault.
type recTargets struct {
	*testTargets

	inception vault.KV
}

func (s recTargets) open(name string, chainCA []byte) (vault.KV, error) {
	if name == testInceptionTarget && s.inception != nil {
		return s.inception, nil
	}

	return s.testTargets.open(name, chainCA)
}

// recFake is a bloc whose mgmt vault is gone, with an inception vault that
// keeps versions and a safe that copies them.
type recFake struct {
	*tdMgmtFake

	srv  *kv2Server
	safe string
}

// recFakeWith leaves the shares and the handoff record in the inception
// vault with two versions of the shares, and the deployment record too when
// the bloc migrated.
func recFakeWith(t *testing.T, migrated bool) *recFake {
	t.Helper()

	f := &recFake{tdMgmtFake: tdMgmtFakeWith(t, verbTeardownRescue), safe: t.TempDir()}
	f.rescued(t)
	f.vaultGone(t)
	f.write(t, "orphans-mgmt", lines("disk-v1 "+tdOpenbao))

	f.srv = &kv2Server{secrets: map[string]*kv2Secret{}, now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	f.srv.put("secret/config/"+testBlocBloc+"/net", map[string]any{"cidr": "10.0.0.0/24"})
	f.srv.put(recShares, map[string]any{"k": recMark + "-shares-1"})
	f.srv.put(recShares, map[string]any{"k": recMark + "-shares-2"})

	if migrated {
		f.srv.put(recHandoff, map[string]any{"k": recMark + "-handoff"})
		f.srv.put(recRecord, map[string]any{"k": recMark + "-record"})
		f.srv.put(recRecord+"/deployments/1", map[string]any{"k": recMark + "-history"})
	}

	web := httptest.NewServer(f.srv)
	t.Cleanup(web.Close)

	c, err := vault.NewClient(&vault.Config{Address: web.URL, Token: "t"})
	must(t, err)

	f.t.targets = recTargets{testTargets: f.targets, inception: vault.NewSafe(c)}

	self, err := os.Executable()
	must(t, err)
	writeFake(t, filepath.Join(f.bin, "safe"), "#!/bin/sh\n"+helperModeEnv+"=safe exec '"+self+"' \"$@\"\n")
	must(t, os.WriteFile(filepath.Join(f.safe, fakeSafeRC), []byte(web.URL), 0o600))

	f.t.genesis.environ = append(slices.Clone(f.t.genesis.environ), "HOME="+f.safe, "DEBUG=1", "VAULT_TOKEN="+recMark+"-token")

	return f
}

// run runs a verb and checks that nothing it leaves outside the vault holds
// a value from it.
func (f *recFake) run(t *testing.T, verb func(Job) (int, error)) (int, mgmtRecords) {
	t.Helper()

	j, buf := newTestJob(t)

	code, err := verb(j)
	if err != nil {
		t.Fatalf("run = %d, %v", code, err)
	}

	state, _ := os.ReadFile(f.movePath())
	calls, _ := os.ReadFile(filepath.Join(f.safe, "safe-calls"))

	for what, b := range map[string][]byte{"the job's records": buf.Bytes(), "the move's file": state, "safe's arguments and environment": calls} {
		if bytes.Contains(b, []byte(recMark)) {
			t.Errorf("%s hold a value from the vault", what)
		}
	}

	if bytes.Contains(calls, []byte("DEBUG")) {
		t.Error("safe ran with DEBUG set")
	}

	return code, mgmtRecordsOf(t, buf)
}

func (f *recFake) sweep(t *testing.T) (int, mgmtRecords) {
	t.Helper()

	return f.run(t, func(j Job) (int, error) { return f.t.sweepMgmtDirector(t.Context(), j) })
}

func (f *recFake) mgmtBosh(t *testing.T) (int, mgmtRecords) {
	t.Helper()

	return f.run(t, func(j Job) (int, error) { return f.t.mgmtBosh(t.Context(), j) })
}

func (f *recFake) movePath() string { return filepath.Join(f.tdDir(), tdRecordMoveName) }

// copies are the paths that safe was asked to copy.
func (f *recFake) copies(t *testing.T) int {
	t.Helper()

	b, err := os.ReadFile(filepath.Join(f.safe, "safe-calls"))
	if err != nil {
		return 0
	}

	return strings.Count(string(b), `"--deep"`)
}

// clear fails the test unless a new mgmt vault could be built: neither of
// the two things its kit refuses over is there.
func (f *recFake) clear(t *testing.T) {
	t.Helper()

	if f.srv.found(recShares) {
		t.Error("the kit would refuse to initialize a new vault over the old shares")
	}

	if f.srv.found(recRecord) {
		t.Error("the kit would refuse to deploy a new vault over the old record")
	}
}

func wantStates(t *testing.T, s *kv2Server, p string, want ...string) {
	t.Helper()

	if got := s.states(p); !slices.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", p, got, want)
	}
}

func TestTeardownMovesTheRecordOfAMigratedVaultAside(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, true)

	code, got := f.sweep(t)
	if code != 0 || len(got.warnings()) != 0 {
		t.Fatalf("sweep-mgmt-director = %d, %q, %q", code, got.steps(), got.logs)
	}

	if s := got.steps(); s[len(s)-1] != "step_finished "+tdStepRetireRecord+" succeeded" {
		t.Errorf("steps = %q", s)
	}

	f.clear(t)
	wantStates(t, f.srv, recSharesTo, "1 alive "+recMark+"-shares-1", "2 alive "+recMark+"-shares-2")
	wantStates(t, f.srv, recHandoffTo, "1 alive "+recMark+"-handoff")
	wantStates(t, f.srv, recRecordTo, "1 alive "+recMark+"-record")
	wantStates(t, f.srv, recRecord+"/deployments/1", "1 alive "+recMark+"-history")

	fi, err := os.Stat(f.movePath())
	must(t, err)

	if fi.Mode().Perm() != 0o600 {
		t.Errorf("the move's file is %v", fi.Mode().Perm())
	}

	// A second run has nothing left to move.
	code, got = f.sweep(t)
	if msg := got.finished(tdStepRetireRecord).Message; code != 0 || !strings.HasPrefix(msg, "skipped") || f.copies(t) != 3 {
		t.Errorf("a second sweep = %d, %q after %d copies", code, msg, f.copies(t))
	}

	if code, got = f.mgmtBosh(t); code != 0 {
		t.Errorf("mgmt-bosh = %d, %q", code, got.logs)
	}
}

func TestTeardownMovesOnlyTheSharesOfAVaultThatNeverMigrated(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, false)

	code, got := f.sweep(t)
	if code != 0 || len(got.warnings()) != 0 {
		t.Fatalf("sweep-mgmt-director = %d, %q, %q", code, got.steps(), got.logs)
	}

	f.clear(t)
	wantStates(t, f.srv, recSharesTo, "1 alive "+recMark+"-shares-1", "2 alive "+recMark+"-shares-2")

	if want := []string{"secret/config/" + testBlocBloc + "/net", recSharesTo}; !slices.Equal(f.srv.paths(), slices.Sorted(slices.Values(want))) {
		t.Errorf("the vault holds %q", f.srv.paths())
	}
}

// The bastion's clock may be behind the inception vault's, and a first move
// still moves everything.
func TestTeardownMovesARecordNewerThanItsOwnClock(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, true)
	for _, s := range f.srv.secrets {
		s.created = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	}

	code, got := f.sweep(t)
	if code != 0 || f.copies(t) != 3 {
		t.Fatalf("sweep-mgmt-director = %d after %d copies, %q", code, f.copies(t), got.logs)
	}

	f.clear(t)
}

// A version that was deleted, destroyed, or dropped by the vault stays as it
// was in the copy.
func TestTeardownKeepsTheStateOfEachRetiredVersion(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, false)
	f.srv.secrets[recShares] = &kv2Secret{created: f.srv.now, first: 3, versions: []*kv2Version{
		{Destroyed: true}, {Data: map[string]any{"k": recMark + "-old"}, Deleted: true}, {Data: map[string]any{"k": recMark + "-new"}},
	}}

	code, got := f.sweep(t)
	if code != 0 {
		t.Fatalf("sweep-mgmt-director = %d, %q", code, got.logs)
	}

	f.clear(t)
	wantStates(t, f.srv, recSharesTo, "1 destroyed", "2 destroyed", "3 destroyed", "4 deleted "+recMark+"-old", "5 alive "+recMark+"-new")
}

// A run that is cut off leaves each original whole or its copy checked, the
// mgmt director stays until the next run has finished the move, and that
// run goes on under the same time.
func TestTeardownFinishesAMoveThatWasCutOff(t *testing.T) {
	t.Parallel()

	const removes = "DELETE secret/metadata/"

	rel := func(p string) string { return removes + strings.TrimPrefix(p, "secret/") }

	for name, tc := range map[string]struct {
		cut    func(t *testing.T, f *recFake)
		undo   func(t *testing.T, f *recFake)
		copies int
	}{
		"in the first copy": {
			func(t *testing.T, f *recFake) {
				t.Helper()
				must(t, os.WriteFile(filepath.Join(f.safe, "safe-fails"), nil, 0o600))
			},
			func(t *testing.T, f *recFake) {
				t.Helper()
				must(t, os.Remove(filepath.Join(f.safe, "safe-fails")))
			}, 4,
		},
		"after the first copy": {
			func(_ *testing.T, f *recFake) { f.srv.fail = func(r string) bool { return r == rel(recShares) } },
			func(_ *testing.T, f *recFake) { f.srv.fail = nil }, 3,
		},
		"after the first removal": {
			func(_ *testing.T, f *recFake) {
				f.srv.fail = func(r string) bool { return r == "GET secret/metadata/"+strings.TrimPrefix(recHandoffTo, "secret/") }
			},
			func(_ *testing.T, f *recFake) { f.srv.fail = nil }, 3,
		},
		"before the last removal": {
			func(_ *testing.T, f *recFake) { f.srv.fail = func(r string) bool { return r == rel(recRecord) } },
			func(_ *testing.T, f *recFake) { f.srv.fail = nil }, 3,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := recFakeWith(t, true)
			tc.cut(t, f)

			code, got := f.sweep(t)
			if code == 0 || refusedWith(got) != codeTeardownRecordFailed {
				t.Fatalf("a cut sweep = %d, %q", code, got.logs)
			}

			code, got = f.mgmtBosh(t)
			if code == 0 || refusedWith(got) != codeTeardownRecordUnfinished {
				t.Fatalf("mgmt-bosh over an unfinished move = %d, %q", code, got.logs)
			}

			tc.undo(t, f)

			f.t.now = func() time.Time { return time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC) }

			code, got = f.sweep(t)
			if code != 0 {
				t.Fatalf("the next sweep = %d, %q", code, got.logs)
			}

			f.clear(t)
			wantStates(t, f.srv, recSharesTo, "1 alive "+recMark+"-shares-1", "2 alive "+recMark+"-shares-2")
			wantStates(t, f.srv, recHandoffTo, "1 alive "+recMark+"-handoff")
			wantStates(t, f.srv, recRecordTo, "1 alive "+recMark+"-record")

			if n := f.copies(t); n != tc.copies {
				t.Errorf("safe copied %d times, want %d", n, tc.copies)
			}

			if code, got = f.mgmtBosh(t); code != 0 {
				t.Errorf("mgmt-bosh = %d, %q", code, got.logs)
			}
		})
	}
}

// A copy that differs from its original is never taken for one.
func TestTeardownKeepsAnOriginalWhoseCopyDiffers(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, false)
	f.srv.fail = func(r string) bool {
		// The copy of the second version is lost once it was written.
		if to := f.srv.secrets[recSharesTo]; r == "GET secret/metadata/"+strings.TrimPrefix(recSharesTo, "secret/") && to != nil {
			to.versions[1].Data = map[string]any{"k": "other"}
		}

		return false
	}

	code, got := f.sweep(t)
	if code == 0 || refusedWith(got) != codeTeardownRecordFailed {
		t.Fatalf("sweep = %d, %q", code, got.logs)
	}

	if msg := got.finished(tdStepRetireRecord).Message; !strings.Contains(msg, "version 2") {
		t.Errorf("the refusal says %q", msg)
	}

	wantStates(t, f.srv, recShares, "1 alive "+recMark+"-shares-1", "2 alive "+recMark+"-shares-2")
}

// A new mgmt vault may be built before an unfinished move is marked as
// finished. Its own shares never go over the copy of the old ones.
func TestTeardownKeepsAnEarlierCopyFromTheNextVault(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, false)

	code, got := f.sweep(t)
	if code != 0 {
		t.Fatalf("sweep = %d, %q", code, got.logs)
	}

	var st map[string]any

	b, err := os.ReadFile(f.movePath())
	must(t, err)
	must(t, json.Unmarshal(b, &st))
	delete(st, "finished")

	b, err = json.Marshal(st)
	must(t, err)
	must(t, os.WriteFile(f.movePath(), b, 0o600))

	f.srv.now = time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	f.srv.put(recShares, map[string]any{"k": recMark + "-next"})

	f.t.now = func() time.Time { return time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC) }

	code, got = f.sweep(t)
	if code != 0 {
		t.Fatalf("the next sweep = %d, %q", code, got.logs)
	}

	f.clear(t)
	wantStates(t, f.srv, recSharesTo, "1 alive "+recMark+"-shares-1", "2 alive "+recMark+"-shares-2")
	wantStates(t, f.srv, testVaultSecrets+"/vault/seal/retired/20270201T000000Z/keys", "1 alive "+recMark+"-next")
}

// A move that cannot start warns, changes nothing, and stops neither its own
// job nor the rest of the teardown.
func TestTeardownGoesOnWhenTheRecordCannotMove(t *testing.T) {
	t.Parallel()

	version := func(line string) func(*testing.T, *recFake) {
		return func(t *testing.T, f *recFake) {
			t.Helper()
			must(t, os.WriteFile(filepath.Join(f.safe, recSafeVersion), []byte(line), 0o600))
		}
	}

	for name, tc := range map[string]struct {
		spoil func(t *testing.T, f *recFake)
		want  string
	}{
		"the inception vault is stopped": {func(_ *testing.T, f *recFake) {
			f.t.targets = recTargets{testTargets: &testTargets{vaults: map[string]*testKV{tdMgmt: f.mgmtKV}}}
		}, "inception vault"},
		"the inception vault does not answer": {func(_ *testing.T, f *recFake) {
			f.srv.fail = func(string) bool { return true }
		}, "inception vault"},
		"the vault keeps no versions": {func(_ *testing.T, f *recFake) { f.srv.v1 = true }, "versions"},
		"safe is missing": {func(_ *testing.T, f *recFake) {
			look := f.t.genesis.lookPath
			f.t.genesis.lookPath = func(name string) (string, error) {
				if name == "safe" {
					return "", exec.ErrNotFound
				}

				return look(name)
			}
		}, "safe"},
		"safe is too old":             {version("safe v1.27.2\n"), "1.28.0"},
		"safe is a pre-release":       {version("safe v1.28.0-rc.1\n"), "1.28.0"},
		"safe is a development build": {version("safe (development build)\n"), "1.28.0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := recFakeWith(t, true)
			tc.spoil(t, f)

			before := f.srv.paths()

			code, got := f.sweep(t)
			if code != 0 {
				t.Fatalf("sweep = %d, %q", code, got.logs)
			}

			w := got.warnings()
			if len(w) != 1 || !strings.HasPrefix(w[0], codeTeardownRecordKept+": ") || !strings.Contains(w[0], tc.want) {
				t.Errorf("warnings = %q", w)
			}

			if !slices.Equal(f.srv.paths(), before) || len(f.srv.writes) != 0 || f.copies(t) != 0 {
				t.Errorf("the vault changed: %q", f.srv.writes)
			}

			if _, err := os.Stat(f.movePath()); !os.IsNotExist(err) {
				t.Errorf("the move left a file: %v", err)
			}

			if code, got = f.mgmtBosh(t); code != 0 {
				t.Errorf("mgmt-bosh = %d, %q", code, got.logs)
			}
		})
	}
}

// Without a director, nobody can tell whether a disk of the vault is left.
func TestTeardownKeepsTheRecordOnceTheDirectorIsGone(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, true)
	must(t, os.WriteFile(filepath.Join(f.tdDir(), tdMgmtDeletedName), nil, 0o600))

	code, got := f.sweep(t)
	if w := got.warnings(); code != 0 || len(w) != 1 || !strings.Contains(w[0], "disk") {
		t.Fatalf("sweep = %d, %q", code, w)
	}

	if len(f.srv.writes) != 0 {
		t.Errorf("the vault changed: %q", f.srv.writes)
	}
}

// A disk of the vault that is still listed stops the job before the move.
func TestTeardownKeepsTheRecordWhileADiskIsListed(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, true)
	fake := strings.Replace(tdFakeBosh, `clean-up) : > "$out/orphans-mgmt"; echo cleaned ;;`, `clean-up) echo cleaned ;;`, 1)
	writeFake(t, filepath.Join(f.bin, "bosh"), fake)

	code, got := f.sweep(t)
	if code == 0 || refusedWith(got) != codeTeardownSweepFailed {
		t.Fatalf("sweep = %d, %q", code, got.logs)
	}

	if len(f.srv.writes) != 0 {
		t.Errorf("the vault changed: %q", f.srv.writes)
	}
}

func TestTeardownDryRunMovesNoRecord(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, true)
	f.dry = true

	code, got := f.sweep(t)

	msg := got.finished(tdStepRetireRecord).Message
	if code != 0 || !strings.HasPrefix(msg, "dry run: would move") || !strings.Contains(msg, recRecord) {
		t.Fatalf("a dry sweep = %d, %q", code, msg)
	}

	if len(f.srv.writes) != 0 || f.copies(t) != 0 {
		t.Errorf("the vault changed: %q", f.srv.writes)
	}

	if _, err := os.Stat(f.movePath()); !os.IsNotExist(err) {
		t.Errorf("a dry run left a file: %v", err)
	}
}

// plan runs the plan, fails the test if it wrote anything, and returns its
// lines about the mgmt director's sweep and its lines about no verb.
func (f *recFake) plan(t *testing.T) (sweep, unwind []string) {
	t.Helper()

	before, writes, copies := f.srv.paths(), len(f.srv.writes), f.copies(t)
	state, _ := os.ReadFile(f.movePath())

	code, got := f.run(t, func(j Job) (int, error) { return f.t.plan(t.Context(), j) })
	if code != 0 {
		t.Fatalf("plan = %d, %q", code, got.logs)
	}

	after, _ := os.ReadFile(f.movePath())
	if !slices.Equal(f.srv.paths(), before) || len(f.srv.writes) != writes || f.copies(t) != copies || !bytes.Equal(after, state) {
		t.Errorf("the plan changed the vault or the move's file: %q", f.srv.writes)
	}

	for _, l := range got.logs {
		l = strings.TrimSpace(strings.TrimPrefix(l, "stdout: "))
		if rest, ok := strings.CutPrefix(l, verbTeardownSweepMgmtDirector+": "); ok {
			sweep = append(sweep, rest)
		}

		if rest, ok := strings.CutPrefix(l, "unwind: "); ok {
			unwind = append(unwind, rest)
		}
	}

	return sweep, unwind
}

func holds(lines []string, parts ...string) bool {
	return slices.ContainsFunc(lines, func(l string) bool {
		return !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(l, p) })
	})
}

func TestTeardownPlanListsTheRecordUntilItHasMoved(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, true)
	stopped := recTargets{testTargets: &testTargets{vaults: map[string]*testKV{tdMgmt: f.mgmtKV}}}
	running := f.t.targets

	if work, _ := f.plan(t); !holds(work, "would move ", recShares, recHandoff, recRecord) {
		t.Errorf("before the sweep, the plan says %q", work)
	}

	f.t.targets = stopped

	code, got := f.sweep(t)
	if code != 0 || len(got.warnings()) != 1 {
		t.Fatalf("sweep = %d, %q", code, got.logs)
	}

	if work, _ := f.plan(t); len(work) != 1 || !holds(work, "cannot tell whether", "cannot be reached") {
		t.Errorf("with a kept record nobody can read, the plan says %q", work)
	}

	f.t.targets = running

	if work, _ := f.plan(t); len(work) != 1 || !holds(work, "would move ", recShares, recRecord) {
		t.Errorf("with a kept record, the plan says %q", work)
	}

	if code, got = f.sweep(t); code != 0 || len(got.warnings()) != 0 {
		t.Fatalf("a second sweep = %d, %q", code, got.logs)
	}

	f.clear(t)

	if work, _ := f.plan(t); !slices.Equal(work, []string{"nothing left to do"}) {
		t.Errorf("after the move, the plan says %q", work)
	}
}

func TestTeardownPlanSaysWhyTheRecordWouldStay(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, true)
	must(t, os.WriteFile(filepath.Join(f.safe, recSafeVersion), []byte("safe v1.27.2\n"), 0o600))

	if work, _ := f.plan(t); !holds(work, "would leave ", recShares, "1.28.0") {
		t.Errorf("the plan says %q", work)
	}
}

// Once the director is gone no verb moves the record, so the plan names it
// apart from the verbs, whose next step the operator would otherwise repeat
// for nothing.
func TestTeardownPlanNamesARecordThatNoVerbMoves(t *testing.T) {
	t.Parallel()

	f := recFakeWith(t, true)
	must(t, os.WriteFile(filepath.Join(f.tdDir(), tdMgmtDeletedName), nil, 0o600))

	work, unwind := f.plan(t)
	if !slices.Equal(work, []string{"nothing left to do"}) || !holds(unwind, "still holds", recShares, recRecord) {
		t.Errorf("the plan says %q, and of no verb %q", work, unwind)
	}

	f.srv.fail = func(string) bool { return true }

	if _, unwind = f.plan(t); !holds(unwind, "cannot tell whether") {
		t.Errorf("with a vault that does not answer, the plan says %q", unwind)
	}
}
