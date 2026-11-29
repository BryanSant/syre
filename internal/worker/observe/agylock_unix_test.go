//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package observe

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The probe sees an exclusive flock as agy takes it, and doesn't keep one itself.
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
	f, err := os.Open(path) // agy's open: its own file description
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("lock: %v (the probe left a lock behind?)", err)
	}
	if got := agyLockProbe(path); got != agyLockHeld {
		t.Fatalf("held: %v", got)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if got := agyLockProbe(path); got != agyLockFree {
		t.Fatalf("released: %v", got)
	}
}
