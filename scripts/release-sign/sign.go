package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// probePayload is what check signs to prove the whole chain before a
// release build begins. It never leaves the process.
const probePayload = "release signing check\n"

// signFiles signs sums for version and returns the release's whole
// signature set, after checking it the way a workstation will: against
// trust at now, and with the revocation the material carries being the
// newest one trust knows of.
func signFiles(m material, trust sigchain.Trust, version string, sums []byte, now time.Time) (releaseverify.Files, error) {
	sig, err := sigchain.Sign(m.key, sigchain.CLIRelease.PayloadNamespace, sums)
	if err != nil {
		return releaseverify.Files{}, refusef("sign: %v", err)
	}

	f := releaseverify.Files{
		Sums:          sums,
		SumsSig:       sig,
		Statement:     m.statement.Bytes,
		StatementSig:  m.statement.Signature,
		Revocation:    m.revocation.Bytes,
		RevocationSig: m.revocation.Signature,
	}

	v, err := releaseverify.Verify(trust, version, f, now)
	if err != nil {
		return releaseverify.Files{}, refusef("the signed set does not verify: %v", err)
	}

	shipped, err := sigchain.ParseRevocation(m.revocation.Bytes)
	if err != nil {
		return releaseverify.Files{}, refusef("%s: %v", envRevocation, err)
	}

	if !v.HasRevocation || v.Revocation.Sequence != shipped.Sequence {
		return releaseverify.Files{}, refusef("%s holds revocation %d, older than revocation %d that this binary already trusts; "+
			"store the newest revocation statement in the environment", envRevocation, shipped.Sequence, v.Revocation.Sequence)
	}

	return f, nil
}

// versionFromSums reads the version from a SHA256SUMS file's name, which
// the release build writes as ocfp_<version>_SHA256SUMS.
func versionFromSums(path string) (string, error) {
	base := filepath.Base(path)

	version, ok := strings.CutPrefix(base, "ocfp_")
	if ok {
		version, ok = strings.CutSuffix(version, "_SHA256SUMS")
	}

	if !ok || !releaseverify.ValidVersion(version) || releaseverify.SumsFile(version) != base {
		return "", refusef("%s is not named ocfp_<version>_SHA256SUMS", base)
	}

	return version, nil
}

// readBounded reads path, refusing a file over limit bytes.
func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 G703 -- a release build's own output
	if err != nil {
		return nil, refusef("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()

	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, refusef("read %s: %v", path, err)
	}

	if int64(len(b)) > limit {
		return nil, refusef("%s is longer than %d bytes", path, limit)
	}

	return b, nil
}

// writeSet writes the SHA256SUMS signature to sigPath and the statement
// and revocation with their signatures into setDir. A failure removes
// whatever it wrote, so a failed run leaves no partial set to publish.
func writeSet(f releaseverify.Files, sigPath, setDir string) error {
	if err := os.MkdirAll(setDir, 0o755); err != nil { // #nosec G301 G703 -- public release assets
		return refusef("create %s: %v", setDir, err)
	}

	outputs := []struct {
		path string
		b    []byte
	}{
		{sigPath, f.SumsSig},
		{filepath.Join(setDir, releaseverify.StatementFile), f.Statement},
		{filepath.Join(setDir, releaseverify.StatementFile+releaseverify.SignatureSuffix), f.StatementSig},
		{filepath.Join(setDir, releaseverify.RevocationFile), f.Revocation},
		{filepath.Join(setDir, releaseverify.RevocationFile+releaseverify.SignatureSuffix), f.RevocationSig},
	}

	var written []string

	for _, o := range outputs {
		if err := os.WriteFile(o.path, o.b, 0o644); err != nil { // #nosec G306 G703 -- public release assets
			for _, w := range written {
				_ = os.Remove(w)
			}

			return refusef("write %s: %v", o.path, err)
		}

		written = append(written, o.path)
	}

	return nil
}

// runSign signs a release build's SHA256SUMS file.
func runSign(e env, sumsPath, sigPath, setDir, rootsPath string) error {
	if sumsPath == "" || sigPath == "" || setDir == "" {
		return fmt.Errorf("%w: sign needs --sums, --out, and --set-dir", errUsage)
	}

	version, err := versionFromSums(sumsPath)
	if err != nil {
		return err
	}

	now := e.now().UTC()

	m, err := loadMaterial(e.getenv, now)
	if err != nil {
		return err
	}

	e.warn(m.warning)

	trust, err := loadTrust(rootsPath)
	if err != nil {
		return err
	}

	sums, err := readBounded(sumsPath, releaseverify.MaxSums)
	if err != nil {
		return err
	}

	f, err := signFiles(m, trust, version, sums, now)
	if err != nil {
		return err
	}

	if err := writeSet(f, sigPath, setDir); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(e.stdout, "signed %s with the release signing key with serial %d, good until %s\n",
		filepath.Base(sumsPath), m.parsed.Serial, m.parsed.NotAfter.Format(time.DateOnly))

	return nil
}

// runCheck proves the signing material before a release build begins: it
// signs a probe and verifies it through the whole chain against trust.
func runCheck(e env, rootsPath string) error {
	now := e.now().UTC()

	m, err := loadMaterial(e.getenv, now)
	if err != nil {
		return err
	}

	e.warn(m.warning)

	trust, err := loadTrust(rootsPath)
	if err != nil {
		return err
	}

	if len(trust.Roots) == 0 {
		return refusef("this build has no release signing root built in, so no release it signs can be verified")
	}

	sig, err := sigchain.Sign(m.key, sigchain.CLIRelease.PayloadNamespace, []byte(probePayload))
	if err != nil {
		return refusef("sign the probe: %v", err)
	}

	set := sigchain.Set{
		Statement:   m.statement,
		Payload:     sigchain.Signed{Bytes: []byte(probePayload), Signature: sig},
		Revocations: []sigchain.Signed{m.revocation},
	}

	if _, err := sigchain.Verify(sigchain.CLIRelease, trust, set, now); err != nil {
		return refusef("the signing material does not verify: %v", err)
	}

	_, _ = fmt.Fprintf(e.stdout, "the release signing key with serial %d verifies and is good until %s\n",
		m.parsed.Serial, m.parsed.NotAfter.Format(time.DateOnly))

	return nil
}

// runVerify checks a published release the way a workstation does.
func runVerify(e env, src releaseverify.Source, version, rootsPath string) error {
	if version == "" {
		return fmt.Errorf("%w: verify needs --version", errUsage)
	}

	trust, err := loadTrust(rootsPath)
	if err != nil {
		return err
	}

	v, err := releaseverify.Resolve(e.ctx, src, trust, strings.TrimPrefix(version, "v"), e.now().UTC())
	if err != nil {
		var coded *sigchain.Error
		if errors.As(err, &coded) {
			return refusef("%s: %s (%v)", coded.Code, releaseverify.Reason(err), err)
		}

		return refusef("%v", err)
	}

	_, _ = fmt.Fprintf(e.stdout, "release %s verifies: signed by the release signing key with serial %d, good until %s\n",
		v.Version, v.Statement.Serial, v.Statement.NotAfter.Format(time.DateOnly))

	return nil
}
