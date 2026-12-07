package vault

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// KV is what copying a vault's secrets into another vault reads and
// writes. Safe is one.
type KV interface {
	// GetAll reads every key at path, and fails with ErrSecretNotFound
	// when path holds no secret.
	GetAll(path string) (map[string]any, error)

	// List lists the names under path, where a name that ends in a slash
	// holds more paths.
	List(path string) ([]string, error)

	// Set writes key at path and keeps the other keys there.
	Set(path, key string, value any) error
}

// CopyOutcome is what CopyKey did with a key.
type CopyOutcome int

// The outcomes of CopyKey.
const (
	// CopyWritten is a key the destination lacked, which was written.
	CopyWritten CopyOutcome = iota + 1

	// CopyUpdated is a key whose value differed, which was overwritten.
	CopyUpdated

	// CopySame is a key the destination already held with the same value,
	// which was left alone.
	CopySame

	// CopyConflict is a key whose value differed, which was left alone
	// because the caller did not allow an overwrite.
	CopyConflict
)

// ErrKeyMissingFromSource is returned when the key to copy is not at its
// path in the source vault.
var ErrKeyMissingFromSource = errors.New("the source vault does not hold the key")

// CopyKey copies key at path from src to dst. It reads dst first, and
// writes only when dst lacks the key, or holds another value and overwrite
// is set. After a write it reads the key back and checks that dst holds
// the value src does. It never writes to src. Its errors name the path and
// key, and never a value.
func CopyKey(src, dst KV, path, key string, overwrite bool) (CopyOutcome, error) {
	data, err := src.GetAll(path)
	if err != nil {
		return 0, fmt.Errorf("read %s from the source vault: %w", path, err)
	}

	value, ok := data[key]
	if !ok {
		return 0, fmt.Errorf("%w: %s:%s", ErrKeyMissingFromSource, path, key)
	}

	held, err := readKeys(dst, path)
	if err != nil {
		return 0, fmt.Errorf("read %s from the destination vault: %w", path, err)
	}

	current, has := held[key]

	switch {
	case has && SameValue(value, current):
		return CopySame, nil
	case has && !overwrite:
		return CopyConflict, nil
	}

	err = dst.Set(path, key, value)
	if err != nil {
		return 0, fmt.Errorf("write %s:%s to the destination vault: %w", path, key, err)
	}

	back, err := readKeys(dst, path)
	if err != nil {
		return 0, fmt.Errorf("read %s back from the destination vault: %w", path, err)
	}

	if !SameValue(value, back[key]) {
		return 0, fmt.Errorf("%w: %s:%s", ErrChecksumMismatch, path, key)
	}

	if has {
		return CopyUpdated, nil
	}

	return CopyWritten, nil
}

// readKeys reads every key at path, or none when path holds no secret.
func readKeys(kv KV, path string) (map[string]any, error) {
	data, err := kv.GetAll(path)
	if errors.Is(err, ErrSecretNotFound) {
		return map[string]any{}, nil
	}

	if err != nil {
		return nil, err
	}

	return data, nil
}

// SameValue reports whether a and b are the same vault value, compared as
// the bytes that valueBytes gives. A value that cannot be encoded is the
// same as no other.
func SameValue(a, b any) bool {
	x, err := valueBytes(a)
	if err != nil {
		return false
	}

	y, err := valueBytes(b)
	if err != nil {
		return false
	}

	return bytes.Equal(x, y)
}

// KeyedDigest is the HMAC-SHA-256 of value under key, over the bytes that
// valueBytes gives. It lets two values be compared without either being
// kept or shown.
func KeyedDigest(key []byte, value any) ([]byte, error) {
	b, err := valueBytes(value)
	if err != nil {
		return nil, err
	}

	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(b)

	return mac.Sum(nil), nil
}

// valueBytes is the bytes of a vault value: a string's or a byte slice's
// own bytes, and the JSON of any other value. That is how checksumValue
// reads a value too.
func valueBytes(v any) ([]byte, error) {
	switch t := v.(type) {
	case string:
		return []byte(t), nil
	case []byte:
		return t, nil
	}

	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode a vault value: %w", err)
	}

	return b, nil
}

// WalkKeys calls fn with every path under base that holds a secret, and
// the secret's keys, in sorted order. Unlike the walk of Migrate, any
// read or list it cannot make is an error, so no part of the tree is
// passed over unseen. A path that holds no secret is not one. It stops
// when ctx ends, and when fn returns an error.
func WalkKeys(ctx context.Context, kv KV, base string, fn func(path string, data map[string]any) error) error {
	return walkKeys(ctx, kv, strings.Trim(base, "/"), fn, map[string]bool{})
}

func walkKeys(ctx context.Context, kv KV, path string, fn func(string, map[string]any) error, seen map[string]bool) error {
	if seen[path] {
		return nil
	}

	seen[path] = true

	err := ctx.Err()
	if err != nil {
		return fmt.Errorf("walk %s: %w", path, err)
	}

	data, err := kv.GetAll(path)

	switch {
	case errors.Is(err, ErrSecretNotFound):
	case err != nil:
		return fmt.Errorf("read %s: %w", path, err)
	case len(data) > 0 && !deletedVersion(data):
		err = fn(path, data)
		if err != nil {
			return err
		}
	}

	names, err := kv.List(path)
	if err != nil {
		return fmt.Errorf("list %s: %w", path, err)
	}

	children := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.Trim(n, "/")
		if n != "" {
			children = append(children, n)
		}
	}

	sort.Strings(children)

	for _, c := range children {
		err = walkKeys(ctx, kv, path+"/"+c, fn, seen)
		if err != nil {
			return err
		}
	}

	return nil
}

// deletedVersion reports whether data is what a KV v2 read gives for a
// secret whose latest version was deleted: its metadata, and no data.
func deletedVersion(data map[string]any) bool {
	d, hasData := data["data"]
	_, hasMeta := data["metadata"]

	return len(data) == 2 && hasData && d == nil && hasMeta
}
