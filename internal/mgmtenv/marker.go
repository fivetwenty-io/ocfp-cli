package mgmtenv

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// markerPrefix opens the first line of a generated env file. The SHA-256
// digest of the rest of the file follows it.
const markerPrefix = "# ocfp-generated sha256:"

// markerNote ends the marker line, for whoever opens the file.
const markerNote = " - rendered from the bloc config and vault, so change those and render again rather than edit this file"

// maxEnvFile bounds the env file that Write reads back.
const maxEnvFile = 1 << 20

// Mark returns body with the generated marker as its first line.
func Mark(body []byte) []byte {
	sum := sha256.Sum256(body)

	out := make([]byte, 0, len(markerPrefix)+sha256.Size*2+len(markerNote)+1+len(body))
	out = append(out, markerPrefix...)
	out = append(out, hex.EncodeToString(sum[:])...)
	out = append(out, markerNote...)
	out = append(out, '\n')

	return append(out, body...)
}

// Check returns nil when data opens with a generated marker whose digest
// matches the rest of it, and a refusal with CodeEnvHandEdited otherwise.
// name names the file in the refusal.
func Check(name string, data []byte) error {
	line, body, ok := bytes.Cut(data, []byte("\n"))
	if !ok || !bytes.HasPrefix(line, []byte(markerPrefix)) {
		return Refuse(CodeEnvHandEdited, "the env file %s has no generated marker, so it was written by hand and is left as it is", name)
	}

	digest := line[len(markerPrefix):]
	if len(digest) < sha256.Size*2 {
		return Refuse(CodeEnvHandEdited, "the generated marker of the env file %s is cut short, so the file is left as it is", name)
	}

	sum := sha256.Sum256(body)
	if !bytes.Equal(digest[:sha256.Size*2], []byte(hex.EncodeToString(sum[:]))) {
		return Refuse(CodeEnvHandEdited, "the env file %s was changed after it was generated, so it is left as it is", name)
	}

	return nil
}

// Write writes body, marked, to path, and reports whether the file
// changed. It refuses with CodeEnvHandEdited to replace a file that fails
// Check, and leaves that file as it is. The file is replaced whole, so a
// reader never sees part of it.
func Write(path string, body []byte) (bool, error) {
	want := Mark(body)
	name := filepath.Base(path)

	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, fmt.Errorf("read the env file %s: %w", name, err)
	case !info.Mode().IsRegular():
		return false, Refuse(CodeEnvHandEdited, "the env file %s is not a regular file, so it is left as it is", name)
	case info.Size() > maxEnvFile:
		return false, Refuse(CodeEnvHandEdited, "the env file %s is larger than any generated one, so it is left as it is", name)
	default:
		have, err := os.ReadFile(path) //nolint:gosec // the env file this package writes
		if err != nil {
			return false, fmt.Errorf("read the env file %s: %w", name, err)
		}

		err = Check(name, have)
		if err != nil {
			return false, err
		}

		if bytes.Equal(have, want) {
			return false, nil
		}
	}

	return true, replace(path, want)
}

// replace writes data to a new file beside path and renames it over path.
func replace(path string, data []byte) error {
	dir := filepath.Dir(path)

	err := os.MkdirAll(dir, 0o750)
	if err != nil {
		return fmt.Errorf("make the directory of the env file: %w", err)
	}

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("write the env file: %w", err)
	}

	defer func() { _ = os.Remove(tmp.Name()) }()

	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}

	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}

	if err != nil {
		return fmt.Errorf("write the env file: %w", err)
	}

	err = os.Rename(tmp.Name(), path)
	if err != nil {
		return fmt.Errorf("put the env file in place: %w", err)
	}

	return nil
}
