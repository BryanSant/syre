// Package atomicfile replaces files atomically: a reader sees the old content or the
// new, never a mix, and a crash leaves one of the two.
//
// On Windows a rename over a file fails while any other process (an antivirus scanner,
// the search indexer, a backup tool, a reader polling the file) has it open without
// delete sharing, which Go and most programs never grant. Those holds last milliseconds,
// so Replace retries them for a bounded time (ReplaceTimeout) instead of failing the
// write.
package atomicfile

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ReplaceTimeout bounds how long Replace retries a rename refused because another
// process holds the target (or the source) open.
const ReplaceTimeout = 2 * time.Second

// Write writes data to path through a synced temporary file in the same directory and
// Replace. The temporary file is removed on failure; path keeps its old content.
func Write(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := writeSynced(f, data, mode); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := Replace(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func writeSynced(f *os.File, data []byte, mode os.FileMode) error {
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Replace renames tmp over path, retrying for up to ReplaceTimeout while the rename
// fails because another process holds one of the files open (transient). Any other
// failure, or one that outlasts the timeout, is returned; tmp is left for the caller
// to remove.
func Replace(tmp, path string) error {
	deadline := time.Now().Add(ReplaceTimeout)
	wait := time.Millisecond
	for tries := 1; ; tries++ {
		err := os.Rename(tmp, path)
		if err == nil || !transient(err) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w (another process kept %s open for %s, %d attempts)", err, path, ReplaceTimeout, tries)
		}
		time.Sleep(wait)
		wait = min(2*wait, 50*time.Millisecond)
	}
}
