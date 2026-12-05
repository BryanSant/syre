// Package filelock is an exclusive, cross-process lock on a file: flock on Unix,
// LockFileEx on Windows. The OS releases it when the holder closes the file or dies, so
// a lock file left behind by a crashed process never blocks anyone; only a live holder
// does. The file's content is free for the holder to describe itself (Lock.SetOwner),
// and others can read it while the lock is held (Owner).
package filelock

import (
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// ErrLocked means another holder, in this or another process, has the lock.
var ErrLocked = errors.New("the lock is held")

// Lock is a held lock.
type Lock struct {
	f      *os.File
	unlock func()
	once   sync.Once
}

// TryLock takes the exclusive lock on path, creating the file (not its directory) if
// needed. It does not wait: ErrLocked when it is held. Two TryLocks on the same path
// exclude each other even within one process.
//
// The lock is on the file path names when TryLock returns. A file can be removed while
// another opener waits to lock it (Lock.Remove; on Unix nothing prevents removing an
// open file): whoever then locks the removed file would hold a lock nobody else can see,
// while a newcomer locks the path's new file. So after locking, TryLock checks that path
// still names the locked file, and if not, it lets go and locks the path again.
func TryLock(path string) (*Lock, error) {
	for tries := 0; ; tries++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			if removing(err) && tries < removingTries {
				time.Sleep(time.Millisecond) // another process removes it this instant
				continue
			}
			return nil, err
		}
		unlock, err := lock(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if current(f, path) {
			return &Lock{f: f, unlock: unlock}, nil
		}
		unlock()
		_ = f.Close()
	}
}

// current reports whether path still names the open file f.
func current(f *os.File, path string) bool {
	held, err := f.Stat()
	if err != nil {
		return false
	}
	now, err := os.Stat(path)
	return err == nil && os.SameFile(held, now)
}

// removingTries bounds how long TryLock retries an open that fails while another
// process removes the file (removing): about a second.
const removingTries = 1000

// Remove removes the lock's file and releases the lock. On Unix the file goes while the
// lock is held, so no newcomer can lock it in between, and anyone who opened it before
// finds it gone once they get its lock (TryLock). On Windows an open file cannot be
// removed (Go opens files without FILE_SHARE_DELETE), so the lock is released first and
// the removal fails, leaving the file, when another process opened it meanwhile: nobody
// can ever hold the lock of a removed file there.
func (l *Lock) Remove() error {
	name := l.f.Name()
	if removeWhileHeld {
		err := os.Remove(name)
		l.Release()
		return err
	}
	l.Release()
	return os.Remove(name)
}

// SetOwner replaces the file's content with s (who holds the lock, and anything a later
// holder should know).
func (l *Lock) SetOwner(s string) error {
	if err := l.f.Truncate(0); err != nil {
		return err
	}
	_, err := l.f.WriteAt([]byte(s), 0)
	return err
}

// Previous is the content the file had when this lock was taken: what the previous
// holder last wrote with SetOwner ("" for a new file). Call it before SetOwner.
func (l *Lock) Previous() string {
	b, err := io.ReadAll(io.NewSectionReader(l.f, 0, 1<<20))
	if err != nil {
		return ""
	}
	return string(b)
}

// Release frees the lock. It is safe to call more than once.
func (l *Lock) Release() {
	l.once.Do(func() {
		l.unlock()
		_ = l.f.Close()
	})
}

// Owner reads what the holder of path's lock wrote with SetOwner ("" when unreadable).
func Owner(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
