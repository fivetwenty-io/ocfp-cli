package vault

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SecretVersion is the current version of a secret and when it was
// written. Both are zero where the engine keeps no versions.
type SecretVersion struct {
	Number    int
	UpdatedAt time.Time
}

// ErrVersionUnreadable is returned for metadata whose current version or
// its time is not of its form.
var ErrVersionUnreadable = errors.New("the secret's metadata does not read")

// Version reads the current version of the secret at path from its KV v2
// metadata, which holds no value of the secret. A path on any other
// engine, and one with no metadata, gives the zero SecretVersion.
func (s *Safe) Version(path string) (SecretVersion, error) {
	path = strings.Trim(path, "/")

	isKVv2, err := s.engine.IsKVv2(path)
	if err != nil {
		// Get and List read a path whose engine is unknown as KV v1 too.
		s.logger.Warnw("Failed to detect engine type for a version, assuming KV v1", "path", path, "error", err)

		isKVv2 = false
	}

	if !isKVv2 {
		return SecretVersion{}, nil
	}

	meta, err := s.client.logical.Read(strings.TrimSuffix(s.convertToKVv2ListPath(path), "/"))
	if err != nil {
		return SecretVersion{}, fmt.Errorf("read the metadata of %s: %w", path, err)
	}

	if meta == nil || meta.Data == nil {
		return SecretVersion{}, nil
	}

	number, ok := meta.Data["current_version"].(json.Number)
	if !ok {
		return SecretVersion{}, fmt.Errorf("%w at %s", ErrVersionUnreadable, path)
	}

	n, err := number.Int64()
	if err != nil {
		return SecretVersion{}, fmt.Errorf("%w at %s", ErrVersionUnreadable, path)
	}

	updated, _ := meta.Data["updated_time"].(string)

	at, err := time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		return SecretVersion{}, fmt.Errorf("%w at %s", ErrVersionUnreadable, path)
	}

	return SecretVersion{Number: int(n), UpdatedAt: at}, nil
}
