package filelock

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestLockExcludesUntilReleased(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	l, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if l.Previous() != "" {
		t.Fatalf("previous of a new file: %q", l.Previous())
	}
	if err := l.SetOwner("pid 1"); err != nil {
		t.Fatal(err)
	}
	// Another handle, even in this process, is excluded; the owner stays readable.
	if _, err := TryLock(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}
	if got := Owner(path); got != "pid 1" {
		t.Fatalf("owner while held: %q", got)
	}
	l.Release()
	l.Release()
	l2, err := TryLock(path)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	defer l2.Release()
	if l2.Previous() != "pid 1" {
		t.Fatalf("previous: %q", l2.Previous())
	}
}
