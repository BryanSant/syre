//go:build !windows

package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A waiter that opened the lock file before the holder removed it gets the lock of the
// removed file once the holder lets go, while a newcomer holds the path's new file: the
// check TryLock makes after locking (current) tells it to lock the path again.
func TestALockOfARemovedFileIsNotCurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	held, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	waiter, err := os.OpenFile(path, os.O_RDWR, 0o600) // opened, not yet locked
	if err != nil {
		t.Fatal(err)
	}
	defer waiter.Close()
	if err := held.Remove(); err != nil {
		t.Fatal(err)
	}
	newcomer, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer newcomer.Release()
	unlock, err := lock(waiter)
	if err != nil {
		t.Fatalf("the removed file's lock: %v", err)
	}
	defer unlock()
	if current(waiter, path) {
		t.Fatal("a lock of the removed file counts as the path's lock")
	}
	if _, err := TryLock(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("TryLock beside the newcomer: %v", err)
	}
}
