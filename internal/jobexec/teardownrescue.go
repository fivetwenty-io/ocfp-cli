package jobexec

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// The files of a rescue beyond the create-env ones, which are named for the
// mgmt env.
const (
	tdRescueConfigName = "config-export.json"
	tdRescueExodusName = "exodus-export.json"
)

// tdRescueFileMax is the most of any one file a rescue reads from a deploy
// record or checks on disk.
const tdRescueFileMax = 64 << 20

// tdBoshCreds is how the bosh CLI reaches the mgmt director without
// Genesis: the director's URL, its CA, and its admin client, from the
// rescued exodus data. They reach bosh only through its environment, never
// its arguments, and no message names one but the URL.
type tdBoshCreds struct {
	url, ca, client, secret string
}

// childEnv is environ without any BOSH_ setting, and with the director's
// when c is set. bosh delete-env reaches no director, so it runs with none.
func (c *tdBoshCreds) childEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+4)

	for _, kv := range environ {
		if !strings.HasPrefix(kv, "BOSH_") {
			out = append(out, kv)
		}
	}

	if c == nil {
		return out
	}

	return append(out,
		"BOSH_ENVIRONMENT="+c.url,
		"BOSH_CA_CERT="+c.ca,
		"BOSH_CLIENT="+c.client,
		"BOSH_CLIENT_SECRET="+c.secret)
}

// tdRescueFile is one rescued file, with its size and SHA-256 digest, which
// the marker keeps and no message shows.
type tdRescueFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// tdRescueMarker is the rescue marker: where the rescue is, the deploy
// record its create-env files came from, and each file it holds.
type tdRescueMarker struct {
	Dir     string         `json:"dir"`
	Record  string         `json:"record"`
	Written string         `json:"written"`
	Files   []tdRescueFile `json:"files"`
}

// file is the rescued file named name, if the marker holds one.
func (m *tdRescueMarker) file(name string) (string, bool) {
	for _, f := range m.Files {
		if f.Name == name {
			return filepath.Join(m.Dir, name), true
		}
	}

	return "", false
}

// tdRescue is one run of teardown.rescue.
type tdRescue struct {
	*teardownRun

	// kv is the bloc's vault, and target the safe target it was opened by.
	kv     vault.KV
	target string

	// root is the bloc's rescue directory, and out this run's directory in
	// it.
	root, out string

	// record is the deploy record the create-env files come from.
	record string

	// done is set when a rescue before this one is still whole, and every
	// step then skips.
	done bool
}

//nolint:gochecknoglobals // the verb's registration, which the table needs
var _ = registerVerb(verbs, &verbErrs, verb{name: verbTeardownRescue, cancelBudget: tdBudget, run: runTeardownRescue})

// runTeardownRescue writes the rescue files of the bloc the host serves.
func runTeardownRescue(ctx context.Context, j Job, _ func() (string, error)) (int, error) {
	return hostTeardown().rescueVerb(ctx, j)
}

// rescueVerb writes the mgmt director's create-env state, vars, and
// manifest, and an export of the bloc's config and of every exodus record,
// to a new directory on the bastion's data disk, checks each file, and
// records them in the rescue marker that the later verbs require.
func (t teardownDeploy) rescueVerb(ctx context.Context, j Job) (int, error) {
	x := &tdRescue{teardownRun: t.newRun(verbTeardownRescue, j)}

	return x.runSteps(ctx, []blocStep{
		{blocStepRender, tdCoded(codeTeardownConfigMissing, x.render)},
		{blocStepPreflight, tdCoded(codeTeardownPreflightFailed, x.rescuePreflight)},
		{tdStepRescueCreateEnv, tdCoded(codeTeardownRescueFailed, x.rescueCreateEnv)},
		{tdStepExportConfig, tdCoded(codeTeardownExportFailed, x.exportConfig)},
		{tdStepVerifyRescue, tdCoded(codeTeardownRescueInvalid, x.verifyRescue)},
	})
}

// rescuePreflight takes the bloc's lock, checks the order, and finds a
// rescue that is still whole. Without one, it checks that the rescue
// directory is off the root filesystem and that the bloc's vault answers.
func (x *tdRescue) rescuePreflight(ctx context.Context) (string, int, error) {
	err := x.claim()
	if err != nil {
		return "", 0, err
	}

	// A rescue that is still whole also says how to reach the mgmt director
	// once its vault is gone.
	rerr := x.loadRescue(codeTeardownRescueMissing)

	var refusal *mgmtenv.Refusal
	if rerr != nil && !errors.As(rerr, &refusal) {
		return "", 0, rerr
	}

	if rerr != nil {
		x.direct = nil
	}

	err = x.gather(ctx, blocStepPreflight, codeTeardownDirectorDown, false)
	if err != nil {
		return "", 0, err
	}

	err = x.checkOrder()
	if err != nil {
		return "", 0, err
	}

	switch {
	case rerr == nil:
		x.done = true

		return fmt.Sprintf("the rescue in %s is still whole, so every step skips", x.rescue.Dir), 0, nil
	case x.rescue != nil:
		// A marker whose files no longer match is replaced by a new rescue.
		err = x.j.Log("stdout", refusal.Reason+"; this run writes a new rescue")
		if err != nil {
			return "", 0, err
		}

		x.rescue = nil
	}

	home, err := x.t.home()
	if err != nil || home == "" {
		return "", 0, stepFailed(errors.New("the bastion user's home directory cannot be found"))
	}

	x.root = filepath.Join(home, "ocfp", "rescue", x.bloc)

	err = x.checkPersistent()
	if err != nil {
		return "", 0, err
	}

	x.target = x.bloc + vault.InceptionTargetSuffix

	held, err := x.migratedHeld()
	if err != nil {
		return "", 0, err
	}

	if held {
		x.target = x.mgmt
	}

	x.kv, err = x.t.targets.open(x.target, nil)
	if err == nil {
		_, err = x.kv.List(vault.SecretPrefix)
	}

	if err != nil {
		return "", 0, mgmtenv.Refuse(codeTeardownPreflightFailed, "the bloc's vault, through the safe target %s, does not list %s/ with the target's token, and the rescue reads it", x.target, vault.SecretPrefix)
	}

	return fmt.Sprintf("every verb before %s has finished, %s is on a persistent filesystem, and the bloc's vault answers through %s", x.verb, x.root, x.target), 0, nil
}

// checkPersistent refuses when the rescue directory is on the root
// filesystem, which a bastion rebuild loses. A dry run checks the nearest
// directory that exists, and makes none.
func (x *tdRescue) checkPersistent() error {
	at := x.root

	if x.dry {
		for {
			held, err := fileExists(at)
			if err != nil {
				return stepFailed(err)
			}

			if held || filepath.Dir(at) == at {
				break
			}

			at = filepath.Dir(at)
		}
	} else {
		err := os.MkdirAll(x.root, 0o700)
		if err != nil {
			return stepFailed(fmt.Errorf("make the rescue directory %s: %w", x.root, err))
		}
	}

	off, err := x.t.persistent(at)
	if err != nil {
		return stepFailed(err)
	}

	if !off {
		return mgmtenv.Refuse(codeTeardownRescueNotPersistent,
			"%s is on the root filesystem, which a bastion rebuild loses, and the rescue must outlive the mgmt director; it belongs on the bastion's data disk", x.root)
	}

	return nil
}

// createEnvNames are the create-env files of the mgmt env that a deploy
// record holds, with whether each is required.
func (x *teardownRun) createEnvNames() []struct {
	name     string
	required bool
} {
	return []struct {
		name     string
		required bool
	}{
		{x.mgmt + "-state.json", true},
		{x.mgmt + ".yml", true},
		{x.mgmt + ".vars", false},
		{x.mgmt + "-store.yml", false},
	}
}

// rescueCreateEnv writes the create-env files from the newest deploy
// record of the mgmt env that holds both its state and its manifest, the
// same record Genesis itself would delete the env from.
func (x *tdRescue) rescueCreateEnv(ctx context.Context) (string, int, error) {
	if x.done {
		return "skipped, since the rescue is still whole", 0, nil
	}

	files, err := x.findCreateEnv(ctx)
	if err != nil {
		return "", 0, err
	}

	got := slices.Sorted(func(yield func(string) bool) {
		for n := range files {
			if !yield(n) {
				return
			}
		}
	})

	if x.dry {
		return fmt.Sprintf("dry run: would write %s from the deploy record %s to a new directory in %s, and wrote nothing", strings.Join(got, ", "), x.record, x.root), 0, nil
	}

	x.out = filepath.Join(x.root, x.t.now().UTC().Format(tdTimeFormat))

	err = os.Mkdir(x.out, 0o700)
	if err != nil {
		return "", 0, mgmtenv.Refuse(codeTeardownRescueFailed, "the rescue directory %s cannot be made: %s", x.out, quote(err.Error()))
	}

	for _, n := range got {
		err = writeNew(filepath.Join(x.out, n), files[n])
		if err != nil {
			return "", 0, stepFailed(err)
		}
	}

	return fmt.Sprintf("wrote %s from the deploy record %s to %s", strings.Join(got, ", "), x.record, x.out), 0, nil
}

// findCreateEnv reads the create-env files of the newest deploy record that
// holds both the state and the manifest.
func (x *tdRescue) findCreateEnv(ctx context.Context) (map[string][]byte, error) {
	base := recordsPath(x.mgmt)

	recs, err := x.kv.List(base)
	if err != nil {
		return nil, mgmtenv.Refuse(codeTeardownRescueFailed, "the deploy records of %s cannot be listed in the bloc's vault: %s", x.mgmt, quote(err.Error()))
	}

	slices.Sort(recs)

	wanted := map[string]bool{}
	for _, n := range x.createEnvNames() {
		wanted[n.name] = true
	}

	for _, name := range slices.Backward(recs) {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("read the deploy records: %w", ctx.Err())
		}

		name = strings.TrimSuffix(name, "/")

		rec, err := x.kv.GetAll(path.Join(base, name))
		if err != nil {
			return nil, mgmtenv.Refuse(codeTeardownRescueFailed, "the deploy record %s of %s cannot be read: %s", name, x.mgmt, quote(err.Error()))
		}

		if action, _ := rec["action"].(string); action != "deploy" {
			continue
		}

		files, err := artifactFiles(rec, wanted)
		if err != nil {
			return nil, mgmtenv.Refuse(codeTeardownRescueFailed, "the artifacts of the deploy record %s of %s cannot be read: %s", name, x.mgmt, quote(err.Error()))
		}

		whole := true

		for _, n := range x.createEnvNames() {
			if n.required && len(files[n.name]) == 0 {
				whole = false
			}
		}

		if whole {
			x.record = name

			return files, nil
		}
	}

	return nil, mgmtenv.Refuse(codeTeardownRescueFailed, "no deploy record of %s in the bloc's vault holds both its create-env state and its manifest", x.mgmt)
}

// artifactFiles reads the files of the record's artifacts whose base names
// wanted holds. A file that is empty is left out.
func artifactFiles(rec map[string]any, wanted map[string]bool) (map[string][]byte, error) {
	blob, err := artifactsBlob(rec)
	if err != nil || blob == "" {
		return nil, err
	}

	zr, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(blob)))
	if err != nil {
		return nil, fmt.Errorf("decode the artifacts: %w", err)
	}

	tr := tar.NewReader(zr)
	out := map[string][]byte{}

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}

		if err != nil {
			return nil, fmt.Errorf("decode the artifacts: %w", err)
		}

		name := path.Base(h.Name)
		if h.Typeflag != tar.TypeReg || !wanted[name] || h.Size <= 0 {
			continue
		}

		if h.Size > tdRescueFileMax {
			return nil, fmt.Errorf("the artifact %s is larger than the rescue reads", name)
		}

		b, err := io.ReadAll(io.LimitReader(tr, tdRescueFileMax))
		if err != nil {
			return nil, fmt.Errorf("decode the artifact %s: %w", name, err)
		}

		out[name] = b
	}
}

// exportConfig writes every secret under secret/config/<bloc> and under
// secret/exodus, each as a JSON object of path to keys. The exodus export
// must hold how to reach the mgmt director, which the later verbs read.
func (x *tdRescue) exportConfig(ctx context.Context) (string, int, error) {
	if x.done {
		return "skipped, since the rescue is still whole", 0, nil
	}

	cfgBase := path.Join(vault.SecretPrefix, "config", x.bloc)
	exoBase := path.Join(vault.SecretPrefix, "exodus")

	cfg, err := x.export(ctx, cfgBase)
	if err != nil {
		return "", 0, err
	}

	exo, err := x.export(ctx, exoBase)
	if err != nil {
		return "", 0, err
	}

	if len(cfg) == 0 {
		return "", 0, mgmtenv.Refuse(codeTeardownExportFailed, "%s holds no secret in the bloc's vault", cfgBase)
	}

	_, err = x.credsFrom(exo)
	if err != nil {
		return "", 0, err
	}

	if x.dry {
		return fmt.Sprintf("dry run: would export %d secrets under %s and %d under %s, and wrote nothing", len(cfg), cfgBase, len(exo), exoBase), 0, nil
	}

	for name, data := range map[string]map[string]map[string]any{tdRescueConfigName: cfg, tdRescueExodusName: exo} {
		b, err := json.Marshal(data)
		if err != nil {
			return "", 0, stepFailed(fmt.Errorf("encode %s: %w", name, err))
		}

		err = writeNew(filepath.Join(x.out, name), b)
		if err != nil {
			return "", 0, stepFailed(err)
		}
	}

	return fmt.Sprintf("exported %d secrets under %s and %d under %s to %s", len(cfg), cfgBase, len(exo), exoBase, x.out), 0, nil
}

// export reads every secret under base.
func (x *tdRescue) export(ctx context.Context, base string) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}

	err := vault.WalkKeys(ctx, x.kv, base, func(p string, data map[string]any) error {
		out[p] = data

		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("export %s: %w", base, ctx.Err())
		}

		return nil, mgmtenv.Refuse(codeTeardownExportFailed, "%s cannot be exported from the bloc's vault: %s", base, quote(err.Error()))
	}

	return out, nil
}

// directorExodus is where the mgmt director's exodus data is.
func (x *teardownRun) directorExodus() string {
	return path.Join(vault.SecretPrefix, "exodus", x.mgmt, mgmtRepo)
}

// credsFrom reads how to reach the mgmt director from an exodus export.
func (x *teardownRun) credsFrom(exo map[string]map[string]any) (*tdBoshCreds, error) {
	d := exo[x.directorExodus()]
	get := func(k string) string {
		s, _ := d[k].(string)

		return s
	}

	c := &tdBoshCreds{url: get("url"), ca: get("ca_cert"), client: get("admin_username"), secret: get("admin_password")}

	if c.url == "" || c.ca == "" || c.client == "" || c.secret == "" {
		return nil, mgmtenv.Refuse(codeTeardownExportFailed, "the exodus data at %s lacks the director's url, ca_cert, admin_username, or admin_password, which reach the mgmt director once its vault is gone", x.directorExodus())
	}

	return c, nil
}

// verifyRescue checks that every rescued file exists, is not empty, and
// parses, and then writes the rescue marker with each file's size and
// digest.
func (x *tdRescue) verifyRescue(context.Context) (string, int, error) {
	if x.done {
		return "skipped, since the rescue is still whole", 0, nil
	}

	if x.dry {
		return "dry run: wrote nothing, so there is nothing to verify", 0, nil
	}

	m := tdRescueMarker{Dir: x.out, Record: x.record, Written: x.t.now().UTC().Format(tdTimeFormat)}

	entries, err := os.ReadDir(x.out)
	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("read %s: %w", x.out, err))
	}

	for _, e := range entries {
		f, err := checkRescueFile(filepath.Join(x.out, e.Name()))
		if err != nil {
			return "", 0, mgmtenv.Refuse(codeTeardownRescueInvalid, "%s", err.Error())
		}

		m.Files = append(m.Files, f)
	}

	for _, n := range append(x.requiredNames(), tdRescueConfigName, tdRescueExodusName) {
		if _, ok := m.file(n); !ok {
			return "", 0, mgmtenv.Refuse(codeTeardownRescueInvalid, "the rescue in %s lacks %s", x.out, n)
		}
	}

	exo, err := readExport(filepath.Join(x.out, tdRescueExodusName))
	if err == nil {
		_, err = x.credsFrom(exo)
	}

	if err != nil {
		return "", 0, mgmtenv.Refuse(codeTeardownRescueInvalid, "the rescued exodus export does not say how to reach the mgmt director")
	}

	b, err := json.MarshalIndent(m, "", "  ")
	if err == nil {
		err = writeWhole(filepath.Join(x.dir, tdRescueMarkerName), b)
	}

	if err != nil {
		return "", 0, stepFailed(fmt.Errorf("write the rescue marker: %w", err))
	}

	return fmt.Sprintf("verified the %d rescue files in %s, and recorded their sizes and digests in the rescue marker", len(m.Files), x.out), 0, nil
}

// requiredNames are the names of the create-env files a rescue must hold.
func (x *teardownRun) requiredNames() []string {
	var out []string

	for _, n := range x.createEnvNames() {
		if n.required {
			out = append(out, n.name)
		}
	}

	return out
}

// checkRescueFile checks that the file at p is not empty and parses as
// what its name says, and returns its size and digest.
func checkRescueFile(p string) (tdRescueFile, error) {
	name := filepath.Base(p)

	b, err := readCapped(p)
	if err != nil {
		return tdRescueFile{}, err
	}

	if len(b) == 0 {
		return tdRescueFile{}, fmt.Errorf("the rescue file %s is empty", name)
	}

	var v any

	switch filepath.Ext(name) {
	case ".json":
		err = json.Unmarshal(b, &v)
	default:
		err = yaml.Unmarshal(b, &v)
	}

	if err != nil || v == nil {
		return tdRescueFile{}, fmt.Errorf("the rescue file %s does not parse", name)
	}

	sum := sha256.Sum256(b)

	return tdRescueFile{Name: name, Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])}, nil
}

// readCapped reads the file at p, which must be no larger than a rescue
// reads.
func readCapped(p string) ([]byte, error) {
	f, err := os.Open(p) //nolint:gosec // a file of the bloc's own rescue
	if err != nil {
		return nil, fmt.Errorf("the rescue file %s cannot be read: %w", filepath.Base(p), err)
	}

	defer func() { _ = f.Close() }()

	b, err := io.ReadAll(io.LimitReader(f, tdRescueFileMax+1))
	if err != nil {
		return nil, fmt.Errorf("the rescue file %s cannot be read: %w", filepath.Base(p), err)
	}

	if len(b) > tdRescueFileMax {
		return nil, fmt.Errorf("the rescue file %s is larger than a rescue reads", filepath.Base(p))
	}

	return b, nil
}

// readExport reads an export file the rescue wrote.
func readExport(p string) (map[string]map[string]any, error) {
	b, err := readCapped(p)
	if err != nil {
		return nil, err
	}

	var out map[string]map[string]any

	err = json.Unmarshal(b, &out)
	if err != nil {
		return nil, fmt.Errorf("the rescue file %s does not parse", filepath.Base(p))
	}

	return out, nil
}

// writeNew writes data to a file at p that must not exist yet, readable by
// its owner alone.
func writeNew(p string, data []byte) error {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // a file of the bloc's own rescue
	if err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(p), err)
	}

	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}

	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(p), err)
	}

	return nil
}

// loadRescue reads the rescue marker, checks that every file it names
// still has the size and digest it recorded, and reads how to reach the
// mgmt director from the rescued exodus export. Without a marker, or with a
// file that no longer matches, it refuses with code; x.rescue is then set
// only when a marker was read.
func (x *teardownRun) loadRescue(code string) error {
	b, err := os.ReadFile(filepath.Join(x.dir, tdRescueMarkerName))
	if errors.Is(err, fs.ErrNotExist) {
		return mgmtenv.Refuse(code, "no rescue of bloc %s is recorded, and %s must write and verify one before the mgmt vault or the mgmt director goes", x.bloc, verbTeardownRescue)
	}

	if err != nil {
		return stepFailed(fmt.Errorf("read the rescue marker: %w", err))
	}

	var m tdRescueMarker

	err = json.Unmarshal(b, &m)
	if err != nil || m.Dir == "" {
		return mgmtenv.Refuse(code, "the rescue marker of bloc %s does not parse; run %s again", x.bloc, verbTeardownRescue)
	}

	x.rescue = &m

	for _, n := range append(x.requiredNames(), tdRescueConfigName, tdRescueExodusName) {
		if _, ok := m.file(n); !ok {
			return mgmtenv.Refuse(code, "the rescue in %s lacks %s; run %s again", m.Dir, n, verbTeardownRescue)
		}
	}

	for _, f := range m.Files {
		b, err := readCapped(filepath.Join(m.Dir, f.Name))
		if err != nil {
			return mgmtenv.Refuse(code, "%s; run %s again", err.Error(), verbTeardownRescue)
		}

		sum := sha256.Sum256(b)
		if int64(len(b)) != f.Size || hex.EncodeToString(sum[:]) != f.SHA256 {
			return mgmtenv.Refuse(code, "the rescue file %s in %s no longer matches the size and digest the rescue marker recorded; run %s again", f.Name, m.Dir, verbTeardownRescue)
		}
	}

	exo, err := readExport(filepath.Join(m.Dir, tdRescueExodusName))
	if err != nil {
		return mgmtenv.Refuse(code, "%s; run %s again", err.Error(), verbTeardownRescue)
	}

	x.direct, err = x.credsFrom(exo)
	if err != nil {
		return mgmtenv.Refuse(code, "the rescued exodus export does not say how to reach the mgmt director; run %s again", verbTeardownRescue)
	}

	return nil
}
