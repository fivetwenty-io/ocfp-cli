// Package releaseverify checks an ocfp release's signature set before a
// bastion installs that release.
//
// Each release carries its SHA256SUMS file, an SSHSIG over the exact
// bytes of that file made by the release signing key, the release
// signing key's statement signed by the offline root, and the root's
// newest revocation statement. Verify runs the set through sigchain
// against the roots built into this binary and today's date, and only
// then reads the tarball digests from the SHA256SUMS file. The bastion
// checks the tarball it downloads against a digest that came from here,
// so it never trusts a SHA256SUMS file that it fetched for itself.
package releaseverify

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// The names of a release's signature set files, beside its SHA256SUMS.
const (
	// StatementFile is the release signing key's statement.
	StatementFile = "ocfp-release-signing-key.json"
	// RevocationFile is the root's newest revocation statement.
	RevocationFile = "signing-key-revocation.json"
	// SignatureSuffix names the SSHSIG that covers a file.
	SignatureSuffix = ".sig"
)

// MaxSums bounds a SHA256SUMS file. A release lists a dozen assets, so a
// file near this bound is not one the release build wrote.
const MaxSums = 64 << 10

// The codes this package refuses with, beside sigchain's chain codes.
const (
	// CodeRootMissing refuses a check when this binary has no release
	// signing root built in, so it cannot verify any release.
	CodeRootMissing = "OCFP_RELEASE_ROOT_MISSING"
	// CodeVersionInvalid refuses a version that is not a release version.
	CodeVersionInvalid = "OCFP_RELEASE_VERSION_INVALID"
	// CodeSetIncomplete refuses a release that lacks a file of its
	// signature set, as every release published before signing began does.
	CodeSetIncomplete = "OCFP_RELEASE_SIGNATURE_SET_INCOMPLETE"
	// CodeSumsInvalid refuses a SHA256SUMS file that is not in the layout
	// the release build writes.
	CodeSumsInvalid = "OCFP_RELEASE_SUMS_INVALID"
	// CodeAssetMissing refuses a lookup of an asset that the verified
	// SHA256SUMS file does not list.
	CodeAssetMissing = "OCFP_RELEASE_ASSET_MISSING"
	// CodeFetchFailed refuses a release whose files could not be read.
	CodeFetchFailed = "OCFP_RELEASE_FETCH_FAILED"
)

// sumsLine is one line of a SHA256SUMS file as goreleaser writes it: a
// lower-case hex SHA-256, two spaces, and a file name with no directory.
var sumsLine = regexp.MustCompile(`^([0-9a-f]{64})  ([0-9A-Za-z._+-]+)$`)

// Files holds the exact bytes of a release's SHA256SUMS file and its
// signature set.
type Files struct {
	Sums          []byte
	SumsSig       []byte
	Statement     []byte
	StatementSig  []byte
	Revocation    []byte
	RevocationSig []byte
}

// Verified is a release whose signature set passed every check. Assets
// maps each file name the SHA256SUMS file lists to its lower-case hex
// SHA-256.
type Verified struct {
	Version       string
	Statement     sigchain.Statement
	HasRevocation bool
	Revocation    sigchain.Revocation
	Assets        map[string]string
}

// ValidVersion reports whether v is a release version without its
// leading v, such as 0.7.0 or 0.7.0-rc1, in the semantic version form
// that enroll.ValidVersion accepts. Every character such a version holds
// is safe in a URL path and inside a single-quoted shell word.
func ValidVersion(v string) bool { return enroll.ValidVersion(v) }

// SumsFile names the SHA256SUMS file of version.
func SumsFile(version string) string { return "ocfp_" + version + "_SHA256SUMS" }

// LinuxTarball names the linux tarball of version for arch.
func LinuxTarball(version, arch string) string {
	return "ocfp_" + version + "_linux_" + arch + ".tar.gz"
}

// LinuxArches lists the linux architectures a release ships a tarball
// for, which are the ones a bastion can run.
func LinuxArches() []string { return []string{"amd64", "arm64"} }

// SetFiles lists the release asset names of version's signature set, in
// the order a fetch reads them.
func SetFiles(version string) []string {
	return []string{
		SumsFile(version) + SignatureSuffix,
		StatementFile,
		StatementFile + SignatureSuffix,
		RevocationFile,
		RevocationFile + SignatureSuffix,
	}
}

func refuse(code, format string, args ...any) *sigchain.Error {
	return &sigchain.Error{Code: code, Detail: fmt.Sprintf(format, args...)}
}

// Verify checks a release's files against trust at the clock reading
// now. It refuses an invalid version, a missing file, a chain that
// sigchain refuses, a SHA256SUMS file out of layout, and a SHA256SUMS
// file that lists no linux tarball of version, which is how a validly
// signed file of another release shows itself.
func Verify(trust sigchain.Trust, version string, f Files, now time.Time) (Verified, error) {
	if !ValidVersion(version) {
		return Verified{}, refuse(CodeVersionInvalid, "%q is not a release version", version)
	}

	if len(trust.Roots) == 0 {
		return Verified{}, refuse(CodeRootMissing, "this binary has no release signing root built in")
	}

	if err := f.complete(version); err != nil {
		return Verified{}, err
	}

	set := sigchain.Set{
		Statement:   sigchain.Signed{Bytes: f.Statement, Signature: f.StatementSig},
		Payload:     sigchain.Signed{Bytes: f.Sums, Signature: f.SumsSig},
		Revocations: []sigchain.Signed{{Bytes: f.Revocation, Signature: f.RevocationSig}},
	}

	res, err := sigchain.Verify(sigchain.CLIRelease, trust, set, now)
	if err != nil {
		return Verified{}, fmt.Errorf("release %s: %w", version, err)
	}

	assets, err := ParseSums(f.Sums)
	if err != nil {
		return Verified{}, err
	}

	v := Verified{
		Version: version, Statement: res.Statement,
		HasRevocation: res.HasRevocation, Revocation: res.Revocation, Assets: assets,
	}

	if len(v.LinuxTarballDigests()) == 0 {
		return Verified{}, refuse(CodeAssetMissing, "the SHA256SUMS file of release %s lists no linux tarball of that version", version)
	}

	return v, nil
}

func (f Files) complete(version string) error {
	parts := []struct {
		name string
		b    []byte
	}{
		{SumsFile(version), f.Sums},
		{SumsFile(version) + SignatureSuffix, f.SumsSig},
		{StatementFile, f.Statement},
		{StatementFile + SignatureSuffix, f.StatementSig},
		{RevocationFile, f.Revocation},
		{RevocationFile + SignatureSuffix, f.RevocationSig},
	}

	var missing []string

	for _, p := range parts {
		if len(p.b) == 0 {
			missing = append(missing, p.name)
		}
	}

	if len(missing) > 0 {
		return refuse(CodeSetIncomplete, "release %s lacks %s", version, strings.Join(missing, ", "))
	}

	return nil
}

// ParseSums reads a SHA256SUMS file in the layout goreleaser writes and
// returns each name's digest. It refuses a file over MaxSums, a line out
// of layout, a blank line, a carriage return, and a name listed twice. A
// final newline is optional.
func ParseSums(b []byte) (map[string]string, error) {
	if len(b) == 0 || len(b) > MaxSums {
		return nil, refuse(CodeSumsInvalid, "the SHA256SUMS file is empty or longer than %d bytes", MaxSums)
	}

	body := bytes.TrimSuffix(b, []byte("\n"))
	out := map[string]string{}

	for n, line := range strings.Split(string(body), "\n") {
		m := sumsLine.FindStringSubmatch(line)
		if m == nil {
			return nil, refuse(CodeSumsInvalid, "line %d of the SHA256SUMS file is not a digest and a file name", n+1)
		}

		name := m[2]
		if name == "." || name == ".." {
			return nil, refuse(CodeSumsInvalid, "line %d of the SHA256SUMS file names a directory", n+1)
		}

		if _, dup := out[name]; dup {
			return nil, refuse(CodeSumsInvalid, "the SHA256SUMS file lists %s twice", name)
		}

		out[name] = m[1]
	}

	return out, nil
}

// Digest returns the verified SHA-256 of the asset name.
func (v Verified) Digest(name string) (string, error) {
	d, ok := v.Assets[name]
	if !ok {
		return "", refuse(CodeAssetMissing, "release %s lists no %s", v.Version, name)
	}

	return d, nil
}

// LinuxTarballDigests maps each architecture in LinuxArches whose linux
// tarball the release lists to that tarball's verified SHA-256.
func (v Verified) LinuxTarballDigests() map[string]string {
	out := map[string]string{}

	for _, arch := range LinuxArches() {
		if d, ok := v.Assets[LinuxTarball(v.Version, arch)]; ok {
			out[arch] = d
		}
	}

	return out
}
