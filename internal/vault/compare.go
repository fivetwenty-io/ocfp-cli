package vault

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Comparison is what a compare of two vaults found: how many keys of the
// source the destination holds with the same value, and the keys, as
// path:key, that it lacks or holds with another value.
type Comparison struct {
	Matched   int
	Missing   []string
	Differing []string
}

// Clean reports whether the destination holds every key of the source with
// the same value.
func (c Comparison) Clean() bool { return len(c.Missing) == 0 && len(c.Differing) == 0 }

// DestinationReadError says the destination vault could not read Path
// during a compare. It names the path and never a value.
type DestinationReadError struct {
	Path string
	Err  error
}

func (e *DestinationReadError) Error() string {
	return fmt.Sprintf("the destination vault does not read %s: %v", e.Path, e.Err)
}

func (e *DestinationReadError) Unwrap() error { return e.Err }

// CompareTrees compares each key under root in src with the same key in
// dst. It compares HMAC-SHA-256 digests under a random key made for the
// call and held only in memory, in constant time, and it never returns a
// value or a digest. each, when set, runs before each path, and an error
// from it stops the compare. A key that dst holds and src does not is not
// counted, so dst may hold more than src.
func CompareTrees(ctx context.Context, src, dst KV, root string, each func() error) (Comparison, error) {
	var r Comparison

	key := make([]byte, 32)

	_, err := rand.Read(key)
	if err != nil {
		return r, fmt.Errorf("make the digest key: %w", err)
	}

	defer clear(key)

	err = WalkKeys(ctx, src, root, func(path string, data map[string]any) error {
		if each != nil {
			err := each()
			if err != nil {
				return err
			}
		}

		held, err := dst.GetAll(path)
		if err != nil && !errors.Is(err, ErrSecretNotFound) {
			return &DestinationReadError{Path: path, Err: err}
		}

		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}

		sort.Strings(keys)

		for _, k := range keys {
			other, ok := held[k]

			switch {
			case !ok:
				r.Missing = append(r.Missing, path+":"+k)
			case !SameDigest(key, data[k], other):
				r.Differing = append(r.Differing, path+":"+k)
			default:
				r.Matched++
			}
		}

		return nil
	})

	return r, err
}

// SameDigest reports whether a and b have the same keyed digest under key,
// compared in constant time. A value with no digest matches nothing.
func SameDigest(key []byte, a, b any) bool {
	da, err := KeyedDigest(key, a)
	if err != nil {
		return false
	}

	db, err := KeyedDigest(key, b)
	if err != nil {
		return false
	}

	return hmac.Equal(da, db)
}

// NameList joins up to limit names with commas, says how many more there
// are, and says "none" for no names.
func NameList(all []string, limit int) string {
	if len(all) == 0 {
		return "none"
	}

	if len(all) <= limit {
		return strings.Join(all, ", ")
	}

	return strings.Join(all[:limit], ", ") + ", and " + strconv.Itoa(len(all)-limit) + " more"
}
