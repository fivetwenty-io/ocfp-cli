package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
	"github.com/fivetwenty-io/ocfp-cli/internal/releaseverify"
	"github.com/fivetwenty-io/ocfp-cli/sigchain"
)

// nextSuffix names an asset that a re-signing run has uploaded but not
// yet swapped in. A run that stops part way leaves these beside the
// published set, and the next run reads them as proof candidates and
// replaces them.
const nextSuffix = ".next"

// resignOutcome is what a re-signing run did with one release.
type resignOutcome int

const (
	outcomeResigned resignOutcome = iota
	outcomeCurrent
	outcomePlanned
)

// resigner re-signs the supported releases of one repository.
type resigner struct {
	gh            ghClient
	mat           material
	trust         sigchain.Trust
	supportedFrom string
	dryRun        bool
	now           time.Time
	e             env
}

// run re-signs every published release at or above supportedFrom. It
// goes on past a release it refuses, and refuses the run as a whole when
// it refused any release.
func (r resigner) run(ctx context.Context) error {
	if !releaseverify.ValidVersion(r.supportedFrom) {
		return fmt.Errorf("%w: --supported-from %q is not a release version", errUsage, r.supportedFrom)
	}

	rels, err := r.gh.releases(ctx)
	if err != nil {
		return refusef("list the releases: %v", err)
	}

	var failed []string

	counts := map[resignOutcome]int{}

	for _, rel := range rels {
		version, ok := strings.CutPrefix(rel.TagName, "v")
		if rel.Draft || !ok || !releaseverify.ValidVersion(version) || enroll.CompareVersions(version, r.supportedFrom) < 0 {
			continue
		}

		outcome, err := r.release(ctx, rel, version)
		if err != nil {
			r.e.warn(fmt.Sprintf("%s was not re-signed: %v", releaseLabel(rel), err))
			failed = append(failed, rel.TagName)

			continue
		}

		counts[outcome]++
	}

	_, _ = fmt.Fprintf(r.e.stdout, "re-signed %d, already current %d, planned %d, refused %d\n",
		counts[outcomeResigned], counts[outcomeCurrent], counts[outcomePlanned], len(failed))

	if len(failed) > 0 {
		return refusef("refused to re-sign %s", strings.Join(failed, ", "))
	}

	return nil
}

// release re-signs one release. It first proves that the published
// SHA256SUMS file is the one a root-approved key signed, so a changed
// file is never given a fresh signature.
func (r resigner) release(ctx context.Context, rel ghRelease, version string) (resignOutcome, error) {
	assets := assetsByName(rel)

	sumsAsset, ok := assets[releaseverify.SumsFile(version)]
	if !ok {
		return 0, fmt.Errorf("it has no %s", releaseverify.SumsFile(version))
	}

	sums, err := r.gh.download(ctx, sumsAsset, releaseverify.MaxSums)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", sumsAsset.Name, err)
	}

	published, err := r.proveUnchanged(ctx, assets, version, sums)
	if err != nil {
		return 0, err
	}

	if r.isCurrent(published, sums) {
		_, _ = fmt.Fprintf(r.e.stdout, "%s already carries the current signature set\n", releaseLabel(rel))

		return outcomeCurrent, nil
	}

	fresh, err := signFiles(r.mat, r.trust, version, sums, r.now)
	if err != nil {
		return 0, err
	}

	if r.dryRun {
		_, _ = fmt.Fprintf(r.e.stdout, "%s would be re-signed with the release signing key with serial %d\n",
			releaseLabel(rel), r.mat.parsed.Serial)

		return outcomePlanned, nil
	}

	if err := r.publish(ctx, rel, version, fresh); err != nil {
		return 0, err
	}

	_, _ = fmt.Fprintf(r.e.stdout, "%s re-signed with the release signing key with serial %d\n", releaseLabel(rel), r.mat.parsed.Serial)

	return outcomeResigned, nil
}

// proofSet is one statement and SHA256SUMS signature that a release
// carries, published or left by an earlier run under nextSuffix.
type proofSet struct {
	statement, statementSig, sumsSig []byte
}

// proveUnchanged finds a statement and a SHA256SUMS signature among the
// release's assets that verify sums through the chain. It checks each
// pair at the start of its own statement's window, because an older
// signature may have lapsed by today, and with the newest revocation
// the run knows of, so a sums file that a since-withdrawn key signed is
// never re-signed. It returns the published set, which isCurrent reads.
func (r resigner) proveUnchanged(ctx context.Context, assets map[string]ghAsset, version string, sums []byte) (proofSet, error) {
	read := func(name string, limit int64) []byte {
		a, ok := assets[name]
		if !ok {
			return nil
		}

		b, err := r.gh.download(ctx, a, limit)
		if err != nil {
			r.e.warn(fmt.Sprintf("read %s: %v", name, err))

			return nil
		}

		return b
	}

	sigName := releaseverify.SumsFile(version) + releaseverify.SignatureSuffix
	stName := releaseverify.StatementFile
	stSigName := releaseverify.StatementFile + releaseverify.SignatureSuffix

	suffixes := []string{"", nextSuffix}
	statements := make([]proofSet, 0, len(suffixes))
	sumsSigs := make([][]byte, 0, len(suffixes))

	var published proofSet

	for _, suffix := range suffixes {
		st := proofSet{
			statement:    read(stName+suffix, sigchain.MaxStatement),
			statementSig: read(stSigName+suffix, sigchain.MaxSignature),
			sumsSig:      read(sigName+suffix, sigchain.MaxSignature),
		}

		if suffix == "" {
			published = st
		}

		statements = append(statements, st)
		sumsSigs = append(sumsSigs, st.sumsSig)
	}

	for _, st := range statements {
		for _, sig := range sumsSigs {
			if r.verifiesAtItsStart(version, sums, st.statement, st.statementSig, sig) {
				return published, nil
			}
		}
	}

	return proofSet{}, fmt.Errorf("its %s has no signature that verifies through the chain, so it may have changed; "+
		"compare it against the release build by hand", releaseverify.SumsFile(version))
}

func (r resigner) verifiesAtItsStart(version string, sums, statement, statementSig, sumsSig []byte) bool {
	if len(statement) == 0 || len(statementSig) == 0 || len(sumsSig) == 0 {
		return false
	}

	st, err := sigchain.ParseStatement(statement, sigchain.CLIRelease.StatementDomain)
	if err != nil {
		return false
	}

	f := releaseverify.Files{
		Sums: sums, SumsSig: sumsSig, Statement: statement, StatementSig: statementSig,
		Revocation: r.mat.revocation.Bytes, RevocationSig: r.mat.revocation.Signature,
	}

	_, err = releaseverify.Verify(r.trust, version, f, st.NotBefore)

	return err == nil
}

// isCurrent reports whether the published set already carries the
// current key's statement and a signature by that key over sums.
func (r resigner) isCurrent(p proofSet, sums []byte) bool {
	if !bytes.Equal(p.statement, r.mat.statement.Bytes) || !bytes.Equal(p.statementSig, r.mat.statement.Signature) {
		return false
	}

	pub, err := sigchain.ParsePublicKey(r.mat.parsed.Key)
	if err != nil {
		return false
	}

	return sigchain.VerifySignature(pub, sigchain.CLIRelease.PayloadNamespace, sums, p.sumsSig) == nil
}

// publish uploads the fresh set beside the published one under
// nextSuffix, and only once every file is up does it swap each one in,
// so a run that stops part way leaves the old set whole or its pieces
// beside the new one, and the next run can prove the sums again.
func (r resigner) publish(ctx context.Context, rel ghRelease, version string, f releaseverify.Files) error {
	names := releaseverify.SetFiles(version)
	bodies := [][]byte{f.SumsSig, f.Statement, f.StatementSig, f.Revocation, f.RevocationSig}
	assets := assetsByName(rel)
	uploaded := make([]ghAsset, len(names))

	for i, name := range names {
		if stale, ok := assets[name+nextSuffix]; ok {
			if err := r.gh.remove(ctx, stale); err != nil {
				return fmt.Errorf("remove the stale %s: %w", stale.Name, err)
			}
		}

		a, err := r.gh.upload(ctx, rel, name+nextSuffix, bodies[i])
		if err != nil {
			return fmt.Errorf("upload %s: %w", name+nextSuffix, err)
		}

		uploaded[i] = a
	}

	// The revocation goes first, because a newer revocation beside an old
	// statement is harmless, and the SHA256SUMS signature goes last.
	for _, i := range []int{3, 4, 1, 2, 0} {
		if old, ok := assets[names[i]]; ok {
			if err := r.gh.remove(ctx, old); err != nil {
				return fmt.Errorf("remove the old %s: %w", old.Name, err)
			}
		}

		if err := r.gh.rename(ctx, uploaded[i], names[i]); err != nil {
			return fmt.Errorf("rename %s: %w", uploaded[i].Name, err)
		}
	}

	return nil
}

// runResign is the resign command.
func runResign(e env, gh ghClient, supportedFrom, rootsPath string, dryRun bool) error {
	if gh.repo == "" || gh.token == "" {
		return fmt.Errorf("%w: resign needs --repo and GITHUB_TOKEN", errUsage)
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

	// A tag name such as v0.7.0 names the same floor as 0.7.0.
	r := resigner{gh: gh, mat: m, trust: trust, supportedFrom: strings.TrimPrefix(supportedFrom, "v"), dryRun: dryRun, now: now, e: e}

	return r.run(e.ctx)
}
