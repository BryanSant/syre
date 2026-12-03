//go:build windows

package observe

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// The probe sees an exclusive LockFileEx as agy takes it on Windows, and doesn't keep one itself.
func TestAgyLockProbe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c1.lock")
	if got := agyLockProbe(path); got != agyLockUnknown {
		t.Fatalf("missing file: %v", got)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := agyLockProbe(path); got != agyLockFree {
		t.Fatalf("unlocked: %v", got)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := windows.Handle(f.Fd())
	var ov windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ov); err != nil {
		t.Fatalf("lock: %v (the probe left a lock behind?)", err)
	}
	if got := agyLockProbe(path); got != agyLockHeld {
		t.Fatalf("held: %v", got)
	}
	_ = windows.UnlockFileEx(h, 0, 1, 0, &ov)
	if got := agyLockProbe(path); got != agyLockFree {
		t.Fatalf("released: %v", got)
	}
}
