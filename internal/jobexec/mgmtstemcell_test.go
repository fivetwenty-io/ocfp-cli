package jobexec

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // BOSH pins stemcells by sha1
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testStemcellMF = "---\nname: bosh-openstack-kvm-ubuntu-noble\nversion: '1.647'\napi_version: 3\n"

// stemcellTarball is a stemcell tarball that holds mf as its stemcell.MF,
// and its sha1.
func stemcellTarball(t *testing.T, mf string) ([]byte, string) {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for _, f := range []struct{ name, body string }{{"./image", "disk image"}, {"./stemcell.MF", mf}} {
		must(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.body)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(f.body))
		must(t, err)
	}

	must(t, tw.Close())
	must(t, gz.Close())

	sum := sha1.Sum(buf.Bytes()) //nolint:gosec // BOSH pins stemcells by sha1

	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestParseBoshStemcellsReadsNamesAndVersions(t *testing.T) {
	t.Parallel()

	out := []byte(`Using environment '192.0.2.4' as client 'admin'
{"Tables":[{"Content":"stemcells","Rows":[` +
		`{"name":"bosh-openstack-kvm-ubuntu-noble","version":"1.647*","os":"ubuntu-noble","cid":"sc-1"},` +
		`{"name":"bosh-openstack-kvm-ubuntu-noble","version":"1.10","os":"ubuntu-noble","cid":"sc-2"}]}],"Blocks":null}`)

	got, err := parseBoshStemcells(out)
	must(t, err)

	want := []mgmtStemcellID{
		{Name: "bosh-openstack-kvm-ubuntu-noble", Version: "1.647"},
		{Name: "bosh-openstack-kvm-ubuntu-noble", Version: "1.10"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("parseBoshStemcells = %+v", got)
	}

	if _, err := parseBoshStemcells([]byte("no json here")); err == nil {
		t.Error("output with no JSON parsed")
	}
}

func TestParseStemcellManifestKeepsTheVersionAsWritten(t *testing.T) {
	t.Parallel()

	for mf, want := range map[string]string{
		testStemcellMF:                "1.647",
		"name: s\nversion: 1.10\n":    "1.10",
		"name: s\nversion: \"621\"\n": "621",
		"name: s\nversion: 621\n":     "621",
	} {
		got, err := parseStemcellManifest([]byte(mf))
		if err != nil || got.Version != want {
			t.Errorf("parseStemcellManifest(%q) = %+v, %v, want version %s", mf, got, err, want)
		}
	}

	for _, mf := range []string{"name: s\n", "version: '1'\n", "[not: a map"} {
		if _, err := parseStemcellManifest([]byte(mf)); err == nil {
			t.Errorf("parseStemcellManifest(%q) gave no error", mf)
		}
	}
}

func TestReadStemcellManifestFindsItInTheTarball(t *testing.T) {
	t.Parallel()

	data, _ := stemcellTarball(t, testStemcellMF)
	path := filepath.Join(t.TempDir(), mgmtTarball)
	must(t, os.WriteFile(path, data, 0o600))

	got, err := readStemcellManifest(path)
	if err != nil || got != (mgmtStemcellID{Name: "bosh-openstack-kvm-ubuntu-noble", Version: "1.647"}) {
		t.Errorf("readStemcellManifest = %+v, %v", got, err)
	}

	must(t, os.WriteFile(path, []byte("not a tarball"), 0o600))

	if _, err := readStemcellManifest(path); err == nil {
		t.Error("a file that is no tarball was read")
	}
}

func TestStemcellRecordRoundTrips(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "stemcell-x.json")

	got, err := readStemcellRecord(path)
	if err != nil || got != nil {
		t.Errorf("no record read as %+v, %v", got, err)
	}

	want := mgmtStemcellID{Name: "s", Version: "1.10"}
	must(t, writeStemcellRecord(path, want))

	got, err = readStemcellRecord(path)
	if err != nil || got == nil || *got != want {
		t.Errorf("record read as %+v, %v", got, err)
	}

	must(t, os.WriteFile(path, []byte("{garbled"), 0o600))

	if got, err := readStemcellRecord(path); err != nil || got != nil {
		t.Errorf("a garbled record read as %+v, %v", got, err)
	}
}

func TestBoundedBufferKeepsTheFirstBytes(t *testing.T) {
	t.Parallel()

	var b boundedBuffer

	n, err := b.Write(bytes.Repeat([]byte("x"), mgmtListMax-1))
	if err != nil || n != mgmtListMax-1 || b.over {
		t.Fatalf("first write = %d, %v, over %v", n, err, b.over)
	}

	n, err = b.Write([]byte("yz"))
	if err != nil || n != 2 || !b.over || b.Len() != mgmtListMax {
		t.Errorf("second write = %d, %v, over %v, len %d", n, err, b.over, b.Len())
	}
}

func TestHTTPFetchNeverNamesTheURL(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ok" {
			http.NotFound(w, r)

			return
		}

		_, _ = io.WriteString(w, "stemcell bytes")
	}))

	var got bytes.Buffer

	must(t, httpFetch(t.Context(), srv.URL+"/ok", &got))

	if got.String() != "stemcell bytes" {
		t.Errorf("fetched %q", got.String())
	}

	missing := srv.URL + "/private-path?token=hidden-value"

	err := httpFetch(t.Context(), missing, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("a 404 gave %v", err)
	}

	srv.Close()

	for _, src := range []string{missing, "::not a url"} {
		err = httpFetch(t.Context(), src, io.Discard)
		if err == nil || strings.Contains(err.Error(), "hidden-value") || strings.Contains(err.Error(), "private-path") || strings.Contains(err.Error(), "not a url") {
			t.Errorf("httpFetch(%q) = %v, want an error that does not name the URL", src, err)
		}
	}
}
