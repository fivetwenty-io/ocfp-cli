package jobexec

import (
	"archive/tar"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/vault"
)

// deployRecords is the part of the bloc's vault that holds the records
// Genesis keeps of each deploy of an env. Safe implements it.
type deployRecords interface {
	List(path string) ([]string, error)
	GetAll(path string) (map[string]any, error)
}

// errNoDeployRecords is a vault that cannot list Genesis's deploy records.
var errNoDeployRecords = errors.New("the bloc's vault cannot list deploy records")

// recordsPath is where Genesis keeps the deploy records of env, one per
// deploy, each named for the time it was made.
func recordsPath(env string) string {
	return path.Join(vault.SecretPrefix, "exodus", env, mgmtRepo, "deployments")
}

// recordedState finds the create-env state in the newest of Genesis's deploy
// records of the env that holds one, with the time of the state file. An
// env whose manifests Genesis keeps in vault has its state nowhere else once
// a deploy ends, and Genesis starts the next deploy from it by itself.
func (p mgmtPreflight) recordedState() (time.Time, bool, error) {
	if p.records == nil {
		return time.Time{}, false, nil
	}

	base := recordsPath(p.paths.env)

	names, err := p.records.List(base)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("list the deploy records of %s in the bloc's vault: %w", p.paths.env, err)
	}

	slices.Sort(names)

	for _, name := range slices.Backward(names) {
		name = strings.TrimSuffix(name, "/")

		rec, err := p.records.GetAll(path.Join(base, name))
		if err != nil {
			return time.Time{}, false, fmt.Errorf("read the deploy records of %s in the bloc's vault: %w", p.paths.env, err)
		}

		if action, _ := rec["action"].(string); action != "deploy" {
			continue
		}

		mod, ok, err := stateInArtifacts(rec, p.paths.stateName())
		if err != nil {
			return time.Time{}, false, fmt.Errorf("read the deploy records of %s: record %s: %w", p.paths.env, name, err)
		}

		if ok {
			return mod, true, nil
		}
	}

	return time.Time{}, false, nil
}

// stateInArtifacts reports whether the artifacts of the deploy record rec
// hold a create-env state file named state that is not empty, with its time.
// Genesis stores the artifacts as a gzipped tar, base64 encoded and split
// across the keys artifacts[0], artifacts[1], and so on, or in one key,
// artifacts, in records it made before it split them. Nothing that the
// artifacts hold is read beyond the names and sizes of their files.
func stateInArtifacts(rec map[string]any, state string) (time.Time, bool, error) {
	blob, err := artifactsBlob(rec)
	if err != nil || blob == "" {
		return time.Time{}, false, err
	}

	zr, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(blob)))
	if err != nil {
		return time.Time{}, false, fmt.Errorf("decode its artifacts: %w", err)
	}

	tr := tar.NewReader(zr)

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return time.Time{}, false, nil
		}

		if err != nil {
			return time.Time{}, false, fmt.Errorf("decode its artifacts: %w", err)
		}

		if path.Base(h.Name) == state && h.Typeflag == tar.TypeReg && h.Size > 0 {
			return h.ModTime, true, nil
		}
	}
}

// artifactsBlob joins the chunks of the record's artifacts in order.
func artifactsBlob(rec map[string]any) (string, error) {
	if s, ok := rec["artifacts"].(string); ok {
		return s, nil
	}

	chunks := map[int]string{}

	for k, v := range rec {
		idx, ok := strings.CutPrefix(k, "artifacts[")
		if !ok {
			continue
		}

		n, err := strconv.Atoi(strings.TrimSuffix(idx, "]"))
		if err != nil || !strings.HasSuffix(idx, "]") || n < 0 {
			return "", fmt.Errorf("its artifacts have a key %s", strconv.Quote(k))
		}

		s, ok := v.(string)
		if !ok {
			return "", fmt.Errorf("its artifacts key %s holds no text", strconv.Quote(k))
		}

		chunks[n] = s
	}

	var b strings.Builder

	for i := range len(chunks) {
		s, ok := chunks[i]
		if !ok {
			return "", fmt.Errorf("its artifacts lack chunk %d of %d", i, len(chunks))
		}

		b.WriteString(s)
	}

	return b.String(), nil
}
