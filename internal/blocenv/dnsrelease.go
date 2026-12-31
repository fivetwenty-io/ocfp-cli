package blocenv

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	yaml "github.com/fivetwenty-io/ocfp-cli/internal/yamlsafe"
)

// The release that carries the bloc's aliases to a director's VMs. bosh-dns
// reads every file at /var/vcap/jobs/*/dns/aliases.json, and only a job's
// template puts one there, so the aliases need a job. ocfp builds its own
// release for that job rather than using bosh-dns-aliases: a runtime config
// that names a release refuses every deployment that pins another version
// of it, and the Blacksmith kit and several forges pin their own. No
// deployment pins ocfp's release or colocates its job, and bosh-dns merges
// every aliases file it finds, so the job sits beside any other aliases.
// bosh-dns reads the aliases files once, when it starts, and keeps the
// first target list it reads for an alias, from the files in name order.
// A VM's jobs restart when its deployment deploys with a changed job, so a
// VM answers for the aliases after its deployment's next deploy. The
// release has no packages, so nothing compiles, and it is built the same
// way each time, so a director that holds its version holds it.
const (
	// dnsAliasesReleaseName names the release, its job, and the job's
	// addon.
	dnsAliasesReleaseName = "ocfp-dns-aliases"
	dnsAliasesJob         = "ocfp-dns-aliases"

	// dnsAliasesVersionPrefix starts the release's version, which ends in
	// the job's fingerprint. A director keeps the first copy of a version
	// it is given, so the version moves with every change to the job. The
	// fingerprint follows a letter, so bosh reads it as text whatever its
	// digits are and never rewrites it as a number.
	dnsAliasesVersionPrefix = "0+fp-"

	// dnsAliasesVersionDigits is how many of the fingerprint's hex digits
	// the version keeps.
	dnsAliasesVersionDigits = 12

	// dnsAliasesTemplate writes the aliases property, a map of each alias
	// to the names that answer for it, as bosh-dns's aliases file.
	dnsAliasesTemplate = `<%=
require "json"
JSON.pretty_generate(p("aliases"))
%>
`
)

// DNSAliasesRelease is the release that carries the aliases job, as the
// tarball bosh upload-release takes.
type DNSAliasesRelease struct {
	Name, Version string

	// Fingerprint is the digest of the job's files.
	Fingerprint string

	Tarball []byte
}

// tarFile is a file of a tarball.
type tarFile struct {
	name string
	body []byte
}

// dnsAliasesRelease builds the release.
func dnsAliasesRelease() (DNSAliasesRelease, error) {
	return buildDNSAliasesRelease(dnsAliasesTemplate)
}

// dnsAliasesJobMF is the job's spec.
func dnsAliasesJobMF() ([]byte, error) {
	return marshal(yaml.MapSlice{
		item("name", dnsAliasesJob),
		item("templates", yaml.MapSlice{item("aliases.json.erb", "dns/aliases.json")}),
		item("packages", []string{}),
		item("properties", yaml.MapSlice{
			item("aliases", yaml.MapSlice{
				item("description", "Each alias that bosh-dns answers for, and the names that answer it"),
				item("default", yaml.MapSlice{}),
			}),
		}),
	})
}

// buildDNSAliasesRelease builds the release with template as the job's
// template, and a version from the digest of the job's files.
func buildDNSAliasesRelease(template string) (DNSAliasesRelease, error) {
	jobMF, err := dnsAliasesJobMF()
	if err != nil {
		return DNSAliasesRelease{}, err
	}

	jobFiles := []tarFile{
		{"job.MF", jobMF},
		{"monit", nil},
		{"templates/aliases.json.erb", []byte(template)},
	}

	fp := sha256.New()
	for _, f := range jobFiles {
		_, _ = fmt.Fprintf(fp, "%s\x00%d\x00", f.name, len(f.body))
		_, _ = fp.Write(f.body)
	}

	fingerprint := hex.EncodeToString(fp.Sum(nil))
	version := dnsAliasesVersionPrefix + fingerprint[:dnsAliasesVersionDigits]

	jobTgz, err := tgz(jobFiles)
	if err != nil {
		return DNSAliasesRelease{}, err
	}

	sum := sha256.Sum256(jobTgz)

	releaseMF, err := marshal(yaml.MapSlice{
		item("name", dnsAliasesReleaseName),
		item("version", version),
		item("commit_hash", fingerprint[:8]),
		item("uncommitted_changes", false),
		item("jobs", []yaml.MapSlice{{
			item("name", dnsAliasesJob),
			item("version", fingerprint),
			item("fingerprint", fingerprint),
			item("sha1", "sha256:"+hex.EncodeToString(sum[:])),
			item("packages", []string{}),
		}}),
		item("packages", []string{}),
	})
	if err != nil {
		return DNSAliasesRelease{}, err
	}

	release, err := tgz([]tarFile{
		{"release.MF", releaseMF},
		{"jobs/" + dnsAliasesJob + ".tgz", jobTgz},
	})
	if err != nil {
		return DNSAliasesRelease{}, err
	}

	return DNSAliasesRelease{Name: dnsAliasesReleaseName, Version: version, Fingerprint: fingerprint, Tarball: release}, nil
}

// tgz returns files as a gzipped tarball, the same bytes for the same files:
// every entry has one fixed time and owner.
func tgz(files []tarFile) ([]byte, error) {
	var buf bytes.Buffer

	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	at := time.Unix(0, 0).UTC()

	for _, f := range files {
		err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: f.name, Mode: 0o644, Size: int64(len(f.body)),
			ModTime: at, Format: tar.FormatUSTAR,
		})
		if err != nil {
			return nil, fmt.Errorf("tar %s: %w", f.name, err)
		}

		_, err = tw.Write(f.body)
		if err != nil {
			return nil, fmt.Errorf("tar %s: %w", f.name, err)
		}
	}

	err := tw.Close()
	if err != nil {
		return nil, fmt.Errorf("close the tarball: %w", err)
	}

	err = zw.Close()
	if err != nil {
		return nil, fmt.Errorf("close the tarball: %w", err)
	}

	return buf.Bytes(), nil
}
