package blocenv

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/goccy/go-yaml"
)

// untar returns the files of a gzipped tarball by name.
func untar(t *testing.T, tgz []byte) map[string][]byte {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		t.Fatal(err)
	}

	files := map[string][]byte{}
	tr := tar.NewReader(zr)

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}

		if err != nil {
			t.Fatal(err)
		}

		if h.Typeflag != tar.TypeReg {
			continue
		}

		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}

		files[h.Name] = b
	}
}

// The release is what bosh upload-release reads and the director checks: a
// release.MF that names one job with the digest of the job's tarball, and
// a job tarball with its job.MF, a monit file, and each template the job.MF
// names.
func TestDNSAliasesReleaseIsAReleaseTheDirectorTakes(t *testing.T) {
	t.Parallel()

	rel, err := dnsAliasesRelease()
	if err != nil {
		t.Fatal(err)
	}

	files := untar(t, rel.Tarball)

	var mf struct {
		Name, Version string
		CommitHash    string `yaml:"commit_hash"`
		Jobs          []struct {
			Name, Version, Fingerprint, SHA1 string
			Packages                         []string
		}
		Packages []any
	}

	err = yaml.Unmarshal(files["release.MF"], &mf)
	if err != nil {
		t.Fatal(err)
	}

	if mf.Name != rel.Name || mf.Version != rel.Version || mf.CommitHash == "" || len(mf.Jobs) != 1 || len(mf.Packages) != 0 {
		t.Fatalf("release.MF\n%s", files["release.MF"])
	}

	job := mf.Jobs[0]
	jobTgz, ok := files["jobs/"+dnsAliasesJob+".tgz"]
	sum := sha256.Sum256(jobTgz)

	if !ok || job.Name != dnsAliasesJob || job.SHA1 != "sha256:"+hex.EncodeToString(sum[:]) || job.Version != job.Fingerprint || len(job.Packages) != 0 {
		t.Fatalf("release.MF names job %+v, which the tarball does not hold", job)
	}

	jobFiles := untar(t, jobTgz)

	var spec struct {
		Name       string
		Templates  map[string]string
		Packages   []string
		Properties map[string]any
	}

	err = yaml.Unmarshal(jobFiles["job.MF"], &spec)
	if err != nil {
		t.Fatal(err)
	}

	if spec.Name != dnsAliasesJob || spec.Templates["aliases.json.erb"] != "dns/aliases.json" || len(spec.Packages) != 0 || spec.Properties["aliases"] == nil {
		t.Errorf("job.MF\n%s", jobFiles["job.MF"])
	}

	if _, ok := jobFiles["monit"]; !ok {
		t.Error("the job has no monit file")
	}

	for tpl := range spec.Templates {
		if _, ok := jobFiles["templates/"+tpl]; !ok {
			t.Errorf("the job lacks its template %s", tpl)
		}
	}
}

// A director keeps one copy of each release version, and the apply uploads
// the release only when the director lacks its version. A change to the job
// that keeps the version would never reach a director that holds it, so the
// job's fingerprint is pinned to the version: change one, change both.
func TestDNSAliasesReleaseVersionMovesWithItsJob(t *testing.T) {
	t.Parallel()

	rel, err := dnsAliasesRelease()
	if err != nil {
		t.Fatal(err)
	}

	const pinned = "1 7a8f9513d866"

	if got := rel.Version + " " + rel.Fingerprint[:12]; got != pinned {
		t.Errorf("release %s with job fingerprint %s, pinned %q: a change to the job needs a new dnsAliasesReleaseVersion and a new pin", rel.Version, rel.Fingerprint, pinned)
	}
}

// The job's template renders the aliases property as bosh-dns's aliases
// file. The test renders it as the director does, with ruby's ERB and a p
// that reads the property, when the host has ruby.
func TestDNSAliasesTemplateRendersTheAliasesFile(t *testing.T) {
	t.Parallel()

	ruby, err := exec.LookPath("ruby")
	if err != nil {
		t.Skip("no ruby on this host")
	}

	dir := t.TempDir()
	tpl := filepath.Join(dir, "aliases.json.erb")

	err = os.WriteFile(tpl, []byte(dnsAliasesTemplate), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]any{"_.system.example.org": []any{"*.haproxy.net.dep.bosh"}, "system.example.org": []any{"*.haproxy.net.dep.bosh"}}

	props, err := json.Marshal(map[string]any{"aliases": want})
	if err != nil {
		t.Fatal(err)
	}

	script := `require "erb"; require "json"; P = JSON.parse(ARGV[1]); def p(k); P.fetch(k); end; print ERB.new(File.read(ARGV[0])).result(binding)`

	out, err := exec.CommandContext(t.Context(), ruby, "-e", script, tpl, string(props)).Output() //nolint:gosec // the host's ruby and the test's own files
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any

	err = json.Unmarshal(out, &got)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("the template rendered %q: %v", out, err)
	}
}
