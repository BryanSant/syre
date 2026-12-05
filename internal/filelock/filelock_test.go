package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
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

// A lock whose file was removed and created again is not held: a waiter that opened the
// removed file locks the path's new one instead, which the newcomer then cannot lock.
func TestRemoveWhileOthersWait(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	l, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock file still there: %v", err)
	}
	a, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	if _, err := TryLock(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("a newcomer locked a held lock: %v", err)
	}
}

func TestRemoveRacesKeepOneHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	var mu sync.Mutex
	active := 0
	stop := make(chan struct{})
	var remover sync.WaitGroup
	remover.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if l, err := TryLock(path); err == nil {
				_ = l.Remove()
			}
		}
	})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for n := 0; n < 200; {
				l, err := TryLock(path)
				if errors.Is(err, ErrLocked) {
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				n++
				mu.Lock()
				active++
				if active > 1 {
					t.Error("two holders at once")
				}
				mu.Unlock()
				mu.Lock()
				active--
				mu.Unlock()
				l.Release()
			}
		})
	}
	wg.Wait()
	close(stop)
	remover.Wait()
}
