package vault

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrNoVersions is returned for a path whose engine keeps no versions.
var ErrNoVersions = errors.New("the path is not on a KV v2 mount, so it has no versions")

// ErrHistoryUnreadable is returned when a vault's record of a secret's
// versions is not in the form KV v2 gives it.
var ErrHistoryUnreadable = errors.New("the record of the secret's versions cannot be read")

// VersionState is whether one version of a secret can still be read.
type VersionState string

// The states of a version. A deleted one can be brought back, and a
// destroyed one cannot.
const (
	VersionAlive     VersionState = "alive"
	VersionDeleted   VersionState = "deleted"
	VersionDestroyed VersionState = "destroyed"
)

// Version is one version of a secret.
type Version struct {
	Number int
	State  VersionState
}

// History is every version a vault still records of a secret, the oldest
// first, and when the secret's first version was written. It holds no value.
type History struct {
	Created  time.Time
	Versions []Version
}

// Alive reports whether a plain read of the secret finds it, which it does
// while its latest version is there.
func (h History) Alive() bool {
	return len(h.Versions) > 0 && h.Versions[len(h.Versions)-1].State == VersionAlive
}

// VersionedKV is a KV whose secrets keep their earlier versions. Safe is
// one, for a path on a KV v2 mount.
type VersionedKV interface {
	KV

	// History reads the versions of the secret at path, and fails with
	// ErrSecretNotFound when the vault records none.
	History(path string) (History, error)

	// GetVersion reads every key of one version of the secret at path, and
	// fails with ErrSecretNotFound for a version that cannot be read.
	GetVersion(path string, number int) (map[string]any, error)

	// RemoveHistory removes every version of the secret at path at once,
	// and nothing under it. No version can be brought back.
	RemoveHistory(path string) error
}

var _ VersionedKV = (*Safe)(nil)

// History reads the versions of the secret at path from its metadata.
func (s *Safe) History(path string) (History, error) {
	path, err := s.versioned(path)
	if err != nil {
		return History{}, err
	}

	secret, err := s.client.logical.Read(kvV2Path(path, "metadata"))
	if err != nil {
		return History{}, fmt.Errorf("read the versions of %s: %w", path, err)
	}

	if secret == nil || secret.Data == nil {
		return History{}, ErrNoSecretFoundAtPath(path)
	}

	h, err := parseHistory(secret.Data, time.Now())
	if err != nil {
		return History{}, fmt.Errorf("%s: %w", path, err)
	}

	return h, nil
}

// parseHistory reads what a KV v2 metadata read gives. A version whose
// deletion time is still to come, which a mount can set on every write, is
// alive at now.
func parseHistory(data map[string]any, now time.Time) (History, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return History{}, ErrHistoryUnreadable
	}

	var meta struct {
		Created  time.Time `json:"created_time"`
		Versions map[string]struct {
			Deletion  string `json:"deletion_time"`
			Destroyed bool   `json:"destroyed"`
		} `json:"versions"`
	}

	err = json.Unmarshal(b, &meta)
	if err != nil {
		return History{}, ErrHistoryUnreadable
	}

	h := History{Created: meta.Created, Versions: make([]Version, 0, len(meta.Versions))}

	for number, v := range meta.Versions {
		n, err := strconv.Atoi(number)
		if err != nil {
			return History{}, ErrHistoryUnreadable
		}

		state := VersionAlive

		switch {
		case v.Destroyed:
			state = VersionDestroyed
		case v.Deletion != "":
			at, err := time.Parse(time.RFC3339Nano, v.Deletion)
			if err != nil {
				return History{}, ErrHistoryUnreadable
			}

			if !at.After(now) {
				state = VersionDeleted
			}
		}

		h.Versions = append(h.Versions, Version{Number: n, State: state})
	}

	slices.SortFunc(h.Versions, func(a, b Version) int { return a.Number - b.Number })

	return h, nil
}

// GetVersion reads every key of version number of the secret at path. It
// logs nothing.
func (s *Safe) GetVersion(path string, number int) (map[string]any, error) {
	path, err := s.versioned(path)
	if err != nil {
		return nil, err
	}

	secret, err := s.client.logical.ReadWithData(kvV2Path(path, "data"), map[string][]string{"version": {strconv.Itoa(number)}})
	if err != nil {
		return nil, fmt.Errorf("read version %d of %s: %w", number, path, err)
	}

	if secret != nil {
		if data, ok := secret.Data["data"].(map[string]any); ok {
			return data, nil
		}
	}

	return nil, ErrNoSecretFoundAtPath(path)
}

// RemoveHistory deletes the metadata of the secret at path, which takes
// every version with it in the one request.
func (s *Safe) RemoveHistory(path string) error {
	path, err := s.versioned(path)
	if err != nil {
		return err
	}

	_, err = s.client.logical.Delete(kvV2Path(path, "metadata"))
	if err != nil {
		return fmt.Errorf("remove every version of %s: %w", path, err)
	}

	return nil
}

// versioned is path without the slashes around it, once its mount is known
// to be KV v2.
func (s *Safe) versioned(path string) (string, error) {
	path = strings.Trim(path, "/")

	v2, err := s.engine.IsKVv2(path)
	if err != nil {
		return "", fmt.Errorf("find the engine that holds %s: %w", path, err)
	}

	if !v2 || !strings.Contains(path, "/") {
		return "", fmt.Errorf("%s: %w", path, ErrNoVersions)
	}

	return path, nil
}

// kvV2Path is the API path of the secret at path under its mount's part,
// which is data or metadata.
func kvV2Path(path, part string) string {
	mount, rest, _ := strings.Cut(path, "/")

	return mount + "/" + part + "/" + rest
}
