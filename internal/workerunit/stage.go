package workerunit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/enroll"
)

// stage writes the manifest set and fetches the binary into the staging
// directory, then writes the ready file with a new attempt number, which
// triggers the install job. It removes the ready file first, so the job
// never runs on a set that is half replaced.
func (s *Service) stage(ctx context.Context, rel Release, set enroll.ManifestSet, version string, bin enroll.Binary) error {
	dir := s.Layout.P(StagingDir)

	if err := ownDir(dir); err != nil {
		return err
	}

	if err := unlinkNoFollow(dir, readyFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	for _, f := range []struct {
		name string
		data []byte
	}{
		{enroll.ManifestFile, set.Manifest},
		{enroll.ManifestSigFile, set.ManifestSig},
		{enroll.StatementFile, set.Statement},
		{enroll.StatementSigFile, set.StatementSig},
		{enroll.RevocationFile, set.Revocation},
		{enroll.RevocationSigFile, set.RevocationSig},
	} {
		if len(f.data) == 0 {
			if err := unlinkNoFollow(dir, f.name); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}

			continue
		}

		if err := replaceFile(dir, f.name, f.data, 0o644); err != nil {
			return err
		}
	}

	target, err := openTarget(dir, stagedBinary)
	if err != nil {
		return err
	}
	defer func() { _ = target.Close() }()

	src := &chunkSource{
		rel: rel, version: version, arch: bin.Arch, svc: s,
		limited: s.backoff(&enroll.Backoff{Base: limitedBase, Max: limitedMax}),
	}

	if err := enroll.Fetch(ctx, bin, src, target); err != nil {
		return err
	}

	s.attempt++

	return replaceFile(dir, readyFile, []byte(strconv.Itoa(s.attempt)+"\n"), 0o644)
}

// chunkSource reads the chunks of one binary of one version. It reads
// at most one chunk every chunkPace, and it reads a chunk the rate
// limit held back again after the limited backoff, which doubles while
// the limit holds and starts over once a chunk comes through.
type chunkSource struct {
	rel     Release
	version string
	arch    string
	svc     *Service
	limited *enroll.Backoff
	last    time.Time
}

func (c *chunkSource) Chunk(ctx context.Context, index int) ([]byte, error) {
	req := enroll.ChunkRequest{Version: c.version, Arch: c.arch, Index: index}

	var a enroll.ChunkAnswer

	for {
		if err := c.pace(ctx); err != nil {
			return nil, err
		}

		var err error

		a, err = c.rel.Chunk(ctx, req)
		if err != nil {
			return nil, err
		}

		if a.Refusal == nil || a.Refusal.Code != enroll.CodeReleaseRateLimited {
			break
		}

		wait := c.limited.Next()
		c.svc.logf("the rate limit held back chunk %d, so the service reads it again in %s", index, wait)

		if err := c.svc.sleep(ctx, wait); err != nil {
			return nil, err
		}
	}

	if a.Refusal != nil {
		return nil, a.Refusal.Err()
	}

	c.limited.Reset()

	if !a.Answers(req) {
		return nil, &enroll.Error{
			Code:   enroll.CodeReleaseAnswerInvalid,
			Detail: fmt.Sprintf("the answer is not chunk %d of %s for %s", index, c.version, c.arch),
		}
	}

	return a.Chunk, nil
}

// pace waits until chunkPace has passed since the last chunk read, and
// marks this read as the last.
func (c *chunkSource) pace(ctx context.Context) error {
	if !c.last.IsZero() {
		if wait := chunkPace - c.svc.now().Sub(c.last); wait > 0 {
			if err := c.svc.sleep(ctx, wait); err != nil {
				return err
			}
		}
	}

	c.last = c.svc.now()

	return nil
}
