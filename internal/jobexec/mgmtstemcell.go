package jobexec

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1" //nolint:gosec // BOSH pins stemcells by sha1, and the step checks the pin
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fivetwenty-io/ocfp-cli/internal/mgmtenv"
	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// mgmtStepStemcell uploads the env's stemcell to the new director.
const mgmtStepStemcell = "stemcell"

const (
	// mgmtStemcellMax is the largest stemcell the step downloads.
	mgmtStemcellMax = 8 << 30

	// mgmtListMax is the most output of a bosh listing the step reads.
	mgmtListMax = 1 << 20

	// mgmtManifestMax is the largest stemcell.MF the step reads.
	mgmtManifestMax = 1 << 20

	// mgmtTarball is the stemcell's file in the attempt's directory.
	mgmtTarball = "stemcell.tgz"
)

// errStemcellCanceled is a download that a cancel stopped.
var errStemcellCanceled = errors.New("the stemcell download was canceled")

// mgmtStemcellID is a stemcell by the name and version its stemcell.MF
// gives, which is what the director lists.
type mgmtStemcellID struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (s mgmtStemcellID) String() string { return s.Name + "/" + s.Version }

// stemcellRecord is where the step keeps the name and version of the
// stemcell with the given sha1, once it has read them from the tarball.
func (p mgmtPaths) stemcellRecord(sha1 string) string {
	return filepath.Join(p.state, "stemcell-"+sha1+".json")
}

// stemcell downloads the env's pinned stemcell, checks its sha1 against the
// pin, and uploads it to the director, unless the director already lists
// it. The director lists no sha1, so the step matches the name and version
// of the stemcell.MF in the tarball, which it records for later runs.
func (x *mgmtRun) stemcell(ctx context.Context) (string, int, error) {
	listed, code, err := x.directorStemcells(ctx, mgmtStepStemcell)
	if err != nil || code != 0 {
		return "", code, err
	}

	record := x.paths.stemcellRecord(x.rendered.StemcellSHA1)

	known, err := readStemcellRecord(record)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if known != nil && slices.Contains(listed, *known) {
		return "the director already has stemcell " + known.String(), 0, nil
	}

	tarball, err := x.download(ctx)
	if tarball != "" {
		defer func() { _ = os.Remove(tarball) }()
	}

	if errors.Is(err, errStemcellCanceled) {
		return "", 0, ErrCanceled
	}

	if err != nil {
		return "", 0, stepFailed(err)
	}

	id, err := readStemcellManifest(tarball)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	err = writeStemcellRecord(record, id)
	if err != nil {
		return "", 0, stepFailed(err)
	}

	if slices.Contains(listed, id) {
		return "the director already has stemcell " + id.String(), 0, nil
	}

	code, err = x.runGenesis(ctx, mgmtStepStemcell, nil, "bosh", "upload-stemcell", "-n", "--sha1="+x.rendered.StemcellSHA1, tarball)
	if err != nil || code != 0 {
		return "", code, err
	}

	return "uploaded stemcell " + id.String(), 0, nil
}

// download fetches the pinned stemcell into the attempt's directory,
// hashing it as it writes, and returns the tarball's path. A tarball whose
// sha1 is not the pin is removed, and the step refuses it.
func (x *mgmtRun) download(ctx context.Context) (string, error) {
	dir, err := x.attemptDir()
	if err != nil {
		return "", err
	}

	path := filepath.Join(dir, mgmtTarball)

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // a file in the env's own state directory
	if err != nil {
		return "", fmt.Errorf("make the stemcell file: %w", err)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		select {
		case <-x.j.Done():
			cancel()
		case <-ctx.Done():
		}
	}()

	fetch := x.m.fetch
	if fetch == nil {
		fetch = httpFetch
	}

	h := sha1.New() //nolint:gosec // BOSH pins stemcells by sha1
	fetchErr := fetch(ctx, x.rendered.StemcellURL, io.MultiWriter(f, h))
	closeErr := f.Close()

	select {
	case <-x.j.Done():
		return path, errStemcellCanceled
	default:
	}

	if fetchErr != nil {
		return path, fmt.Errorf("download the stemcell: %w", fetchErr)
	}

	if closeErr != nil {
		return path, fmt.Errorf("write the stemcell file: %w", closeErr)
	}

	if hex.EncodeToString(h.Sum(nil)) != x.rendered.StemcellSHA1 {
		return path, mgmtenv.Refuse(mgmtenv.CodeStemcellDigest, "the downloaded stemcell does not have the sha1 that stemcell_sha1 pins, so it was removed")
	}

	return path, nil
}

// attemptDir is the attempt's directory, or a new one when the run resumes
// a deployed director and so made none.
func (x *mgmtRun) attemptDir() (string, error) {
	if x.plan.attempt != "" {
		return x.plan.attempt, nil
	}

	err := os.MkdirAll(x.paths.state, 0o700)
	if err != nil {
		return "", fmt.Errorf("make the state directory of %s: %w", x.paths.env, err)
	}

	dir, err := os.MkdirTemp(x.paths.state, mgmtAttemptPrefix)
	if err != nil {
		return "", fmt.Errorf("make an attempt directory for %s: %w", x.paths.env, err)
	}

	x.plan.attempt = dir

	return dir, nil
}

// directorStemcells lists the stemcells the director has, through
// `genesis <env> bosh stemcells --json`.
func (x *mgmtRun) directorStemcells(ctx context.Context, step string) ([]mgmtStemcellID, int, error) {
	var buf boundedBuffer

	code, err := x.runGenesis(ctx, step, &buf, "bosh", "stemcells", "--json")
	if err != nil || code != 0 {
		return nil, code, err
	}

	if buf.over {
		return nil, 0, stepFailed(errors.New("the director's stemcell list is larger than the step reads"))
	}

	list, err := parseBoshStemcells(buf.Bytes())
	if err != nil {
		return nil, 0, stepFailed(err)
	}

	return list, 0, nil
}

// boundedBuffer keeps the first mgmtListMax bytes written to it, and notes
// whether more came. It never fails a write, so that genesis is not cut off.
type boundedBuffer struct {
	bytes.Buffer

	over bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	room := mgmtListMax - b.Len()
	if len(p) > room {
		b.over = true

		_, _ = b.Buffer.Write(p[:max(room, 0)])

		return len(p), nil
	}

	_, _ = b.Buffer.Write(p)

	return len(p), nil
}

// boshTables is the shape of the bosh CLI's --json output.
type boshTables struct {
	Tables []struct {
		Rows []map[string]any `json:"Rows"`
	} `json:"Tables"`
}

// boshRows reads the rows of the bosh CLI's --json output, which starts at
// its first brace.
func boshRows(out []byte) ([]map[string]any, error) {
	i := bytes.IndexByte(out, '{')
	if i < 0 {
		return nil, errors.New("the bosh output holds no JSON")
	}

	var t boshTables

	err := json.Unmarshal(out[i:], &t)
	if err != nil {
		return nil, fmt.Errorf("read the bosh output: %w", err)
	}

	var rows []map[string]any
	for _, table := range t.Tables {
		rows = append(rows, table.Rows...)
	}

	return rows, nil
}

// parseBoshStemcells reads the name and version of each stemcell that
// `bosh stemcells --json` lists. The version of a stemcell that a
// deployment uses carries a trailing star, which is dropped.
func parseBoshStemcells(out []byte) ([]mgmtStemcellID, error) {
	rows, err := boshRows(out)
	if err != nil {
		return nil, err
	}

	list := make([]mgmtStemcellID, 0, len(rows))
	for _, r := range rows {
		list = append(list, mgmtStemcellID{
			Name:    rowString(r, "name"),
			Version: strings.TrimRight(rowString(r, "version"), "*"),
		})
	}

	return list, nil
}

// rowString is the string a bosh row holds under key, or "".
func rowString(r map[string]any, key string) string {
	s, _ := r[key].(string)

	return s
}

// readStemcellManifest reads the name and version from the stemcell.MF in
// the stemcell tarball at path.
func readStemcellManifest(path string) (mgmtStemcellID, error) {
	f, err := os.Open(path) //nolint:gosec // the step's own tarball
	if err != nil {
		return mgmtStemcellID{}, fmt.Errorf("open the stemcell: %w", err)
	}
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return mgmtStemcellID{}, fmt.Errorf("read the stemcell: %w", err)
	}

	tr := tar.NewReader(gz)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return mgmtStemcellID{}, errors.New("the stemcell holds no stemcell.MF")
		}

		if err != nil {
			return mgmtStemcellID{}, fmt.Errorf("read the stemcell: %w", err)
		}

		if strings.TrimPrefix(hdr.Name, "./") != "stemcell.MF" || hdr.Typeflag != tar.TypeReg {
			continue
		}

		data, err := io.ReadAll(io.LimitReader(tr, mgmtManifestMax+1))
		if err != nil {
			return mgmtStemcellID{}, fmt.Errorf("read the stemcell's stemcell.MF: %w", err)
		}

		if len(data) > mgmtManifestMax {
			return mgmtStemcellID{}, errors.New("the stemcell's stemcell.MF is larger than the step reads")
		}

		return parseStemcellManifest(data)
	}
}

// parseStemcellManifest reads the name and version of a stemcell.MF. The
// version is kept as it is written, so that 1.10 stays 1.10.
func parseStemcellManifest(data []byte) (mgmtStemcellID, error) {
	var mf struct {
		Name    string    `yaml:"name"`
		Version mfVersion `yaml:"version"`
	}

	err := yaml.Unmarshal(data, &mf)
	if err != nil {
		return mgmtStemcellID{}, errors.New("the stemcell's stemcell.MF is not YAML that the step reads")
	}

	if mf.Name == "" || mf.Version == "" {
		return mgmtStemcellID{}, errors.New("the stemcell's stemcell.MF lacks a name or version")
	}

	return mgmtStemcellID{Name: mf.Name, Version: string(mf.Version)}, nil
}

// mfVersion is a stemcell.MF version as it is written. A YAML number such
// as 1.10 would otherwise read as 1.1.
type mfVersion string

// UnmarshalYAML keeps a plain scalar's text, and reads a quoted one.
func (v *mfVersion) UnmarshalYAML(b []byte) error {
	raw := strings.TrimSpace(string(b))

	if strings.HasPrefix(raw, "'") || strings.HasPrefix(raw, `"`) {
		var s string

		err := yaml.Unmarshal(b, &s)
		if err != nil {
			return yaml.In("stemcell version", err)
		}

		*v = mfVersion(s)

		return nil
	}

	if i := strings.Index(raw, " #"); i >= 0 {
		raw = strings.TrimSpace(raw[:i])
	}

	*v = mfVersion(raw)

	return nil
}

// readStemcellRecord reads the name and version recorded for a stemcell,
// or nil when none is.
func readStemcellRecord(path string) (*mgmtStemcellID, error) {
	data, err := os.ReadFile(path) //nolint:gosec // a file in the env's own state directory
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil //nolint:nilnil // no record is an answer, not a fault
	}

	if err != nil {
		return nil, fmt.Errorf("read the stemcell record: %w", err)
	}

	var id mgmtStemcellID

	err = json.Unmarshal(data, &id)
	if err != nil || id.Name == "" || id.Version == "" {
		return nil, nil //nolint:nilnil,nilerr // a record that cannot be read is read again from the tarball
	}

	return &id, nil
}

// writeStemcellRecord records the name and version of a stemcell.
func writeStemcellRecord(path string, id mgmtStemcellID) error {
	data, err := json.Marshal(id)
	if err != nil {
		return fmt.Errorf("record the stemcell: %w", err)
	}

	err = os.WriteFile(path, data, 0o600)
	if err != nil {
		return fmt.Errorf("record the stemcell: %w", err)
	}

	return nil
}

// httpFetch writes what an HTTP GET of src returns to w. Its errors never
// name src.
func httpFetch(ctx context.Context, src string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return errors.New("the stemcell_url pin is not a URL the step can fetch")
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}

		return fmt.Errorf("fetch stemcell_url: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch stemcell_url: the server answered %s", resp.Status)
	}

	n, err := io.Copy(w, io.LimitReader(resp.Body, mgmtStemcellMax+1))
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}

		return fmt.Errorf("fetch stemcell_url: %w", err)
	}

	if n > mgmtStemcellMax {
		return errors.New("fetch stemcell_url: the stemcell is larger than the step downloads")
	}

	return nil
}
