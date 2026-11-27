package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// fakeGitHub serves the part of the releases API a re-signing run uses,
// from memory.
type fakeGitHub struct {
	mu       sync.Mutex
	srv      *httptest.Server
	releases []*fakeRelease
	nextID   int64
	writes   int
	// failRename makes every rename fail, as a run that stops part way.
	failRename bool
}

type fakeRelease struct {
	id     int64
	tag    string
	draft  bool
	assets map[int64]*fakeAsset
}

type fakeAsset struct {
	id   int64
	name string
	body []byte
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()

	g := &fakeGitHub{nextID: 1000}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)

	return g
}

func (g *fakeGitHub) addRelease(tag string, draft bool, files map[string][]byte) *fakeRelease {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.nextID++
	rel := &fakeRelease{id: g.nextID, tag: tag, draft: draft, assets: map[int64]*fakeAsset{}}

	for name, body := range files {
		g.nextID++
		rel.assets[g.nextID] = &fakeAsset{id: g.nextID, name: name, body: body}
	}

	g.releases = append(g.releases, rel)

	return rel
}

func (g *fakeGitHub) files(rel *fakeRelease) map[string][]byte {
	g.mu.Lock()
	defer g.mu.Unlock()

	out := map[string][]byte{}
	for _, a := range rel.assets {
		out[a.name] = append([]byte{}, a.body...)
	}

	return out
}

func (g *fakeGitHub) writeCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.writes
}

func (g *fakeGitHub) assetJSON(a *fakeAsset) map[string]any {
	return map[string]any{"id": a.id, "name": a.name, "url": g.srv.URL + "/repos/o/r/releases/assets/" + strconv.FormatInt(a.id, 10)}
}

func (g *fakeGitHub) find(id int64) (*fakeRelease, *fakeAsset) {
	for _, rel := range g.releases {
		if a, ok := rel.assets[id]; ok {
			return rel, a
		}
	}

	return nil, nil
}

func (g *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer test-token" {
		http.Error(w, "no token", http.StatusUnauthorized)

		return
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/releases":
		g.list(w, r)
	case strings.HasPrefix(r.URL.Path, "/repos/o/r/releases/assets/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/repos/o/r/releases/assets/"), 10, 64)
		g.asset(w, r, id)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/uploads/"):
		id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/uploads/"), "/assets"), 10, 64)
		g.upload(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGitHub) list(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("page") != "1" {
		_, _ = w.Write([]byte("[]"))

		return
	}

	var out []map[string]any

	for _, rel := range g.releases {
		var assets []map[string]any

		ids := make([]int64, 0, len(rel.assets))
		for id := range rel.assets {
			ids = append(ids, id)
		}

		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

		for _, id := range ids {
			assets = append(assets, g.assetJSON(rel.assets[id]))
		}

		out = append(out, map[string]any{
			"id": rel.id, "tag_name": rel.tag, "draft": rel.draft, "assets": assets,
			"upload_url": fmt.Sprintf("%s/uploads/%d/assets{?name,label}", g.srv.URL, rel.id),
		})
	}

	_ = json.NewEncoder(w).Encode(out)
}

func (g *fakeGitHub) asset(w http.ResponseWriter, r *http.Request, id int64) {
	rel, a := g.find(id)
	if a == nil {
		http.NotFound(w, r)

		return
	}

	switch r.Method {
	case http.MethodGet:
		if r.Header.Get("Accept") != "application/octet-stream" {
			http.Error(w, "want octet-stream", http.StatusBadRequest)

			return
		}

		_, _ = w.Write(a.body)
	case http.MethodDelete:
		g.writes++
		delete(rel.assets, id)
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPatch:
		g.writes++

		if g.failRename {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)

			return
		}

		var body struct {
			Name string `json:"name"`
		}

		_ = json.NewDecoder(r.Body).Decode(&body)

		for _, other := range rel.assets {
			if other.name == body.Name {
				http.Error(w, "name taken", http.StatusUnprocessableEntity)

				return
			}
		}

		a.name = body.Name
		_ = json.NewEncoder(w).Encode(g.assetJSON(a))
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

func (g *fakeGitHub) upload(w http.ResponseWriter, r *http.Request, relID int64) {
	var rel *fakeRelease

	for _, candidate := range g.releases {
		if candidate.id == relID {
			rel = candidate
		}
	}

	name := r.URL.Query().Get("name")
	if rel == nil || name == "" {
		http.NotFound(w, r)

		return
	}

	for _, other := range rel.assets {
		if other.name == name {
			http.Error(w, "already_exists", http.StatusUnprocessableEntity)

			return
		}
	}

	body, _ := io.ReadAll(r.Body)

	g.writes++
	g.nextID++
	a := &fakeAsset{id: g.nextID, name: name, body: body}
	rel.assets[a.id] = a

	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(g.assetJSON(a))
}

// releaseFiles returns a release's assets: its SHA256SUMS file and the
// set f signs over it.
func releaseFiles(t *testing.T, f *fixture, version string, sums []byte) map[string][]byte {
	t.Helper()

	st, stSig := f.statement(t)
	rev, revSig := f.revocation(t)

	return map[string][]byte{
		releaseverify.SumsFile(version):                                 sums,
		releaseverify.SumsFile(version) + releaseverify.SignatureSuffix: signed(t, f.online, sigchain.CLIRelease.PayloadNamespace, sums),
		releaseverify.StatementFile:                                     st,
		releaseverify.StatementFile + releaseverify.SignatureSuffix:     stSig,
		releaseverify.RevocationFile:                                    rev,
		releaseverify.RevocationFile + releaseverify.SignatureSuffix:    revSig,
		"ocfp_" + version + "_linux_amd64.tar.gz":                       []byte("tarball"),
	}
}

func filesOf(version string, assets map[string][]byte) releaseverify.Files {
	return releaseverify.Files{
		Sums:          assets[releaseverify.SumsFile(version)],
		SumsSig:       assets[releaseverify.SumsFile(version)+releaseverify.SignatureSuffix],
		Statement:     assets[releaseverify.StatementFile],
		StatementSig:  assets[releaseverify.StatementFile+releaseverify.SignatureSuffix],
		Revocation:    assets[releaseverify.RevocationFile],
		RevocationSig: assets[releaseverify.RevocationFile+releaseverify.SignatureSuffix],
	}
}

// rotation is an old key whose window has lapsed by now and a new key
// signed by the same root, which a re-signing run uses.
type rotation struct {
	old, current *fixture
	now          time.Time
}

func newRotation(t *testing.T) rotation {
	t.Helper()

	old := newFixture(t)
	old.serial = 3
	old.from = time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	old.to = time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)

	current := newFixture(t)
	current.root = old.root
	current.revSeq = 2

	return rotation{old: old, current: current, now: testNow}
}

func (rot rotation) harness(t *testing.T, g *fakeGitHub) *harness {
	t.Helper()

	return &harness{vars: rot.current.environ(t), now: rot.now, client: g.srv.Client()}
}

func (rot rotation) args(t *testing.T, g *fakeGitHub, extra ...string) []string {
	t.Helper()

	return append([]string{
		"resign", "--repo", "o/r", "--supported-from", "0.7.0", "--api", g.srv.URL, "--roots", rot.current.rootsFile(t),
	}, extra...)
}

func TestResignGivesEachSupportedReleaseAFreshSet(t *testing.T) {
	t.Parallel()

	rot := newRotation(t)
	g := newFakeGitHub(t)

	supported := g.addRelease("v0.7.0", false, releaseFiles(t, rot.old, "0.7.0", sumsFor("0.7.0")))
	newer := g.addRelease("v0.8.0-rc1", false, releaseFiles(t, rot.old, "0.8.0-rc1", sumsFor("0.8.0-rc1")))
	older := g.addRelease("v0.6.0", false, releaseFiles(t, rot.old, "0.6.0", sumsFor("0.6.0")))
	draft := g.addRelease("v0.9.0", true, releaseFiles(t, rot.old, "0.9.0", sumsFor("0.9.0")))

	beforeOlder, beforeDraft := g.files(older), g.files(draft)

	// The old signature has lapsed, so the published set no longer verifies today.
	if _, err := releaseverify.Verify(rot.current.trust(t), "0.7.0", filesOf("0.7.0", g.files(supported)), rot.now); sigchain.CodeOf(err) != sigchain.CodeSignatureExpired {
		t.Fatalf("the starting set: %v", err)
	}

	h := rot.harness(t, g)
	if code := h.run(rot.args(t, g)...); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, h.stdout.String(), h.stderr.String())
	}

	h.assertNoKey(t)

	for version, rel := range map[string]*fakeRelease{"0.7.0": supported, "0.8.0-rc1": newer} {
		assets := g.files(rel)

		v, err := releaseverify.Verify(rot.current.trust(t), version, filesOf(version, assets), rot.now)
		if err != nil {
			t.Fatalf("%s after re-signing: %v", version, err)
		}

		if v.Statement.Serial != rot.current.serial || v.Revocation.Sequence != 2 {
			t.Errorf("%s carries serial %d and revocation %d", version, v.Statement.Serial, v.Revocation.Sequence)
		}

		for name := range assets {
			if strings.HasSuffix(name, nextSuffix) {
				t.Errorf("%s still carries %s", version, name)
			}
		}

		if string(assets[releaseverify.SumsFile(version)]) != string(sumsFor(version)) {
			t.Errorf("%s's SHA256SUMS changed", version)
		}
	}

	if fmt.Sprint(g.files(older)) != fmt.Sprint(beforeOlder) || fmt.Sprint(g.files(draft)) != fmt.Sprint(beforeDraft) {
		t.Error("a release below the floor or a draft was touched")
	}

	if !strings.Contains(h.stdout.String(), "re-signed 2, already current 0, planned 0, refused 0") {
		t.Errorf("summary\n%s", h.stdout.String())
	}

	// A second run finds every release current and writes nothing.
	writes := g.writeCount()

	if code := h.run(rot.args(t, g)...); code != 0 || g.writeCount() != writes {
		t.Fatalf("second run: exit %d, %d writes\n%s", code, g.writeCount()-writes, h.stderr.String())
	}

	if !strings.Contains(h.stdout.String(), "already current 2") {
		t.Errorf("second run summary\n%s", h.stdout.String())
	}
}

func TestResignNeverSignsChangedSums(t *testing.T) {
	t.Parallel()

	rot := newRotation(t)
	g := newFakeGitHub(t)

	files := releaseFiles(t, rot.old, "0.7.0", sumsFor("0.7.0"))
	files[releaseverify.SumsFile("0.7.0")] = []byte(strings.Replace(string(sumsFor("0.7.0")), "000000", "ffffff", 1))
	rel := g.addRelease("v0.7.0", false, files)
	before := g.files(rel)

	h := rot.harness(t, g)
	if code := h.run(rot.args(t, g)...); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, h.stderr.String())
	}

	if !strings.Contains(h.stderr.String(), "may have changed") || !strings.Contains(h.stderr.String(), "refused to re-sign v0.7.0") {
		t.Errorf("stderr\n%s", h.stderr.String())
	}

	if fmt.Sprint(g.files(rel)) != fmt.Sprint(before) || g.writeCount() != 0 {
		t.Error("a release with changed sums was written to")
	}
}

func TestResignRefusesAReleaseWithNoSignatureSet(t *testing.T) {
	t.Parallel()

	rot := newRotation(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.7.0", false, map[string][]byte{releaseverify.SumsFile("0.7.0"): sumsFor("0.7.0")})

	h := rot.harness(t, g)
	if code := h.run(rot.args(t, g)...); code != 1 || g.writeCount() != 0 {
		t.Fatalf("exit %d, %d writes\n%s", code, g.writeCount(), h.stderr.String())
	}
}

func TestResignRefusesSumsSignedByAWithdrawnKey(t *testing.T) {
	t.Parallel()

	rot := newRotation(t)
	rot.current.revoked = []uint64{rot.old.serial}
	g := newFakeGitHub(t)
	g.addRelease("v0.7.0", false, releaseFiles(t, rot.old, "0.7.0", sumsFor("0.7.0")))

	h := rot.harness(t, g)
	if code := h.run(rot.args(t, g)...); code != 1 || g.writeCount() != 0 {
		t.Fatalf("exit %d, %d writes\n%s", code, g.writeCount(), h.stderr.String())
	}
}

func TestResignDryRunChangesNothing(t *testing.T) {
	t.Parallel()

	rot := newRotation(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.7.0", false, releaseFiles(t, rot.old, "0.7.0", sumsFor("0.7.0")))

	h := rot.harness(t, g)
	if code := h.run(rot.args(t, g, "--dry-run")...); code != 0 || g.writeCount() != 0 {
		t.Fatalf("exit %d, %d writes\n%s", code, g.writeCount(), h.stderr.String())
	}

	if !strings.Contains(h.stdout.String(), "would be re-signed") || !strings.Contains(h.stdout.String(), "planned 1") {
		t.Errorf("stdout\n%s", h.stdout.String())
	}
}

func TestResignFinishesARunThatStoppedPartWay(t *testing.T) {
	t.Parallel()

	rot := newRotation(t)
	g := newFakeGitHub(t)
	rel := g.addRelease("v0.7.0", false, releaseFiles(t, rot.old, "0.7.0", sumsFor("0.7.0")))

	// The first run uploads the fresh set under .next and then fails to
	// swap any of it in.
	g.failRename = true

	h := rot.harness(t, g)
	if code := h.run(rot.args(t, g)...); code != 1 {
		t.Fatalf("first run: exit %d\n%s", code, h.stderr.String())
	}

	g.mu.Lock()
	g.failRename = false
	g.mu.Unlock()

	if code := h.run(rot.args(t, g)...); code != 0 {
		t.Fatalf("second run: exit %d\n%s", code, h.stderr.String())
	}

	assets := g.files(rel)
	if _, err := releaseverify.Verify(rot.current.trust(t), "0.7.0", filesOf("0.7.0", assets), rot.now); err != nil {
		t.Fatalf("after the second run: %v", err)
	}

	for name := range assets {
		if strings.HasSuffix(name, nextSuffix) {
			t.Errorf("the release still carries %s", name)
		}
	}
}

func TestResignProvesSumsFromAHalfSwappedSet(t *testing.T) {
	t.Parallel()

	rot := newRotation(t)
	g := newFakeGitHub(t)

	// A set where the new statement is already published but the
	// SHA256SUMS signature beside it is still the old key's, with the new
	// signature waiting under .next, as a run that stopped mid-swap leaves.
	files := releaseFiles(t, rot.old, "0.7.0", sumsFor("0.7.0"))
	st, stSig := rot.current.statement(t)
	sigName := releaseverify.SumsFile("0.7.0") + releaseverify.SignatureSuffix
	files[releaseverify.StatementFile] = st
	files[releaseverify.StatementFile+releaseverify.SignatureSuffix] = stSig
	files[sigName+nextSuffix] = signed(t, rot.current.online, sigchain.CLIRelease.PayloadNamespace, sumsFor("0.7.0"))
	rel := g.addRelease("v0.7.0", false, files)

	h := rot.harness(t, g)
	if code := h.run(rot.args(t, g)...); code != 0 {
		t.Fatalf("exit %d\n%s", code, h.stderr.String())
	}

	if _, err := releaseverify.Verify(rot.current.trust(t), "0.7.0", filesOf("0.7.0", g.files(rel)), rot.now); err != nil {
		t.Fatalf("after the run: %v", err)
	}
}

func TestResignRefusesAnUnsafeFloor(t *testing.T) {
	t.Parallel()

	rot := newRotation(t)
	g := newFakeGitHub(t)

	h := rot.harness(t, g)
	args := []string{"resign", "--repo", "o/r", "--supported-from", "latest", "--api", g.srv.URL, "--roots", rot.current.rootsFile(t)}

	if code := h.run(args...); code != 2 {
		t.Fatalf("exit %d, want 2\n%s", code, h.stderr.String())
	}
}

func TestVerifyChecksAPublishedRelease(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	files := releaseFiles(t, f, "0.7.0", sumsFor("0.7.0"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/download/v0.7.0/")
		if b, ok := files[name]; ok {
			_, _ = w.Write(b)

			return
		}

		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	h := &harness{vars: f.environ(t), now: testNow}
	e := env{ctx: t.Context(), getenv: func(string) string { return "" }, now: func() time.Time { return testNow }, stdout: &h.stdout, stderr: &h.stderr}
	src := releaseverify.Source{Client: srv.Client(), DownloadBase: srv.URL + "/download"}

	if err := runVerify(e, src, "v0.7.0", f.rootsFile(t)); err != nil {
		t.Fatalf("runVerify: %v", err)
	}

	if !strings.Contains(h.stdout.String(), "release 0.7.0 verifies") {
		t.Errorf("stdout\n%s", h.stdout.String())
	}

	delete(files, releaseverify.StatementFile)

	err := runVerify(e, src, "0.7.0", f.rootsFile(t))
	if err == nil || !strings.Contains(err.Error(), releaseverify.CodeSetIncomplete) || !strings.Contains(err.Error(), "Releases published before") {
		t.Fatalf("runVerify of an incomplete set: %v", err)
	}
}

func TestResignTakesATagAsTheFloor(t *testing.T) {
	t.Parallel()

	rot := newRotation(t)
	g := newFakeGitHub(t)
	g.addRelease("v0.7.0", false, releaseFiles(t, rot.old, "0.7.0", sumsFor("0.7.0")))
	g.addRelease("v0.6.0", false, releaseFiles(t, rot.old, "0.6.0", sumsFor("0.6.0")))

	h := rot.harness(t, g)
	args := []string{"resign", "--repo", "o/r", "--supported-from", "v0.7.0", "--dry-run", "--api", g.srv.URL, "--roots", rot.current.rootsFile(t)}

	if code := h.run(args...); code != 0 || !strings.Contains(h.stdout.String(), "planned 1") {
		t.Fatalf("exit %d\n%s\n%s", code, h.stdout.String(), h.stderr.String())
	}
}
