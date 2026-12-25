//go:build unix

package ownerrecord_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fivetwenty-io/ocfp-cli/internal/ownerrecord"
)

// The quiet lock waits for a reader's shared lock, gives up when its
// context ends, and once held keeps every reader out until its release.
func TestLockQuietKeepsReadersOut(t *testing.T) {
	t.Parallel()

	_, dir := privateStore(t)
	store := ownerrecord.NewDirStore(dir)

	unlock, err := store.RLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if _, err := store.LockQuiet(short, os.Getuid()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("LockQuiet with a reader in = %v, want the deadline", err)
	}

	if err := unlock(); err != nil {
		t.Fatal(err)
	}

	quiet, err := store.LockQuiet(t.Context(), os.Getuid())
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, ownerrecord.LockFile)
	if ok, err := ownerrecord.TryLockShared(path); err != nil || ok {
		t.Fatalf("a reader got the lock beside LockQuiet (%v, %v)", ok, err)
	}

	for range 2 {
		if err := quiet(); err != nil {
			t.Fatal(err)
		}
	}

	if ok, err := ownerrecord.TryLockShared(path); err != nil || !ok {
		t.Fatalf("a reader did not get the lock after the release (%v, %v)", ok, err)
	}
}

// A lock file that root made would keep the store's own user out of every
// later use, so LockQuiet gives the file to that user, whether it made the
// file itself or found it.
func TestLockQuietGivesTheLockFileToTheStoresUser(t *testing.T) {
	t.Parallel()

	for _, missing := range []bool{true, false} {
		_, dir := privateStore(t)
		path := filepath.Join(dir, ownerrecord.LockFile)

		if missing {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}

		store := ownerrecord.NewDirStore(dir)

		var given []int

		ownerrecord.SetLockGiver(store, func(f *os.File, uid int) error {
			if filepath.Base(f.Name()) != ownerrecord.LockFile {
				t.Errorf("gave %s away, want only the lock file", f.Name())
			}

			given = append(given, uid)

			return f.Chown(uid, -1)
		})

		release, err := store.LockQuiet(t.Context(), os.Getuid())
		if err != nil {
			t.Fatal(err)
		}

		if err := release(); err != nil {
			t.Fatal(err)
		}

		if len(given) != 1 || given[0] != os.Getuid() {
			t.Errorf("missing=%v: the lock file went to %v, want once to %d", missing, given, os.Getuid())
		}
	}
}

// LockQuiet makes no directory, and it holds the store to the named user
// and not to the caller's own.
func TestLockQuietRefusals(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "owner")
	if _, err := ownerrecord.NewDirStore(missing).LockQuiet(t.Context(), os.Getuid()); !errors.Is(err, ownerrecord.ErrNoRecord) {
		t.Fatalf("LockQuiet with no directory = %v, want ErrNoRecord", err)
	}

	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LockQuiet left %s behind (%v)", missing, err)
	}

	if os.Getuid() == 0 {
		t.Skip("a store that root owns is private for every user")
	}

	_, dir := privateStore(t)
	_, err := ownerrecord.NewDirStore(dir).LockQuiet(t.Context(), os.Getuid()+1)
	wantUnsafe(t, "LockQuiet for another user", err)
}
