package hubkey

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/filelock"
)

// localPath is this user's authorized_keys file on this machine.
func localPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("cannot locate the home directory")
	}
	return AuthorizedKeysPath(runtime.GOOS, isAdmin(), home, os.Getenv("ProgramData")), nil
}

// Install allows e on this machine (syred runs this over the user's SSH during the
// hub's bootstrap) and returns the file it changed.
func Install(e Entry) (string, error) {
	path, err := localPath()
	if err != nil {
		return "", err
	}
	changed, err := edit(path, func(old string) (string, bool, error) {
		content, err := Add(old, e)
		return content, err == nil && content != old, err
	})
	if err != nil || changed {
		return path, err
	}
	return path, restrictKeysFile(path)
}

// Uninstall removes workerID from hubID's line on this machine (all of it when
// workerID is empty), and hubID's peer lines once its line is gone. It reports whether
// the file changed.
func Uninstall(hubID, workerID string) (string, bool, error) {
	path, err := localPath()
	if err != nil {
		return "", false, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return path, false, nil
	}
	changed, err := edit(path, func(old string) (string, bool, error) {
		content, changed := Remove(old, hubID, workerID)
		// With no syred on the account left for this hub, its peer lines (which only
		// syred receive can use) go too.
		if len(Allowed(content, hubID)) == 0 {
			var dropped bool
			if content, dropped = RemovePeers(content, hubID, nil); dropped {
				changed = true
			}
		}
		return content, changed, nil
	})
	return path, changed, err
}

// lockWait bounds how long edit waits for another process editing the same file.
const lockWait = 30 * time.Second

// edit applies fn to path's content and replaces the file when fn reports a change. The
// whole read-modify-write holds an exclusive lock on a file beside path, so concurrent
// editors (syred over SSH during bootstrap or uninstall, the daemon syncing peer lines)
// never drop each other's lines, and the new content is written to a temporary file
// and renamed into place, so a crash or a full disk leaves the old file, never an
// empty or partial one.
func edit(path string, fn func(old string) (string, bool, error)) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	lock, err := lockFile(path + ".lock")
	if err != nil {
		return false, fmt.Errorf("lock %s: %w", path, err)
	}
	defer func() { _ = lock.Remove() }()
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	content, changed, err := fn(string(old))
	if err != nil || !changed {
		return false, err
	}
	return true, write(path, content)
}

// lockFile takes the exclusive lock on path, waiting up to lockWait for another holder.
func lockFile(path string) (*filelock.Lock, error) {
	deadline := time.Now().Add(lockWait)
	for {
		l, err := filelock.TryLock(path)
		if !errors.Is(err, filelock.ErrLocked) || time.Now().After(deadline) {
			return l, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// write replaces path's content atomically. A symlinked path is resolved, so the link
// stays and its target is replaced; the file keeps its mode (0600 when new). Windows'
// administrators file gets the DACL sshd insists on.
func write(path, content string) error {
	target := path
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		target = resolved
	}
	mode := os.FileMode(0o600)
	if fi, err := os.Stat(target); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := atomicfile.Write(target, []byte(content), mode); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return restrictKeysFile(target)
}
