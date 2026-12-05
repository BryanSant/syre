package atomicfile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Replacing an executable that may be running. Unix lets a rename replace a running
// binary (the process keeps the old inode). Windows refuses to overwrite or delete the
// image file of a running process but lets it be renamed, so the running file is moved
// aside first, to a name of its own (<exe>.old-<random>): a fixed aside name fails as
// soon as an older aside file is itself still running (an app window started two
// installs ago). Aside files are removed once nothing runs them: by every replace, and
// by SweepAside, which syre and syred call when they start.

// asideMarker separates an executable's name from the suffix of its aside files.
const asideMarker = ".old"

// tmpMarker separates an executable's name from the suffix of a replace's temp file.
const tmpMarker = ".new-"

// ReplaceExecutable copies from over to (mode 0755) through a synced temp file in to's
// directory and a rename, so a running copy keeps running. When to cannot be replaced
// in place (Windows, while it runs), it is moved aside to a unique name first, and put
// back if the new file then cannot take its place. Aside files and temp files of
// earlier replaces that nothing uses any more are removed. The error names the file
// that is in the way.
func ReplaceExecutable(from, to string) error {
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	SweepAside(to)
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.CreateTemp(filepath.Dir(to), filepath.Base(to)+tmpMarker+"*")
	if err != nil {
		return err
	}
	tmp := dst.Name()
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := writeSynced(dst, nil, 0o755); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// One try: a running image does not let go in a moment, as a reader of a data file
	// does (Replace's retries), so it is moved aside at once.
	rerr := os.Rename(tmp, to)
	if rerr == nil {
		return nil
	}
	if _, err := os.Lstat(to); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace %s: %w", to, rerr)
	}
	aside, err := asideName(to)
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// A running image may be renamed; a scanner holding it a moment is waited out.
	if err := Replace(to, aside); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace %s: it cannot be overwritten (%v) nor moved aside to %s (%v); a process holds %s open: end it and try again",
			to, rerr, aside, err, to)
	}
	if err := Replace(tmp, to); err != nil {
		_ = os.Rename(aside, to)
		_ = os.Remove(tmp)
		return fmt.Errorf("replace %s: moved the old file aside, but the new one cannot take its place: %w", to, err)
	}
	_ = os.Remove(aside) // fails while it still runs; a later sweep removes it
	return nil
}

func asideName(exe string) (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return exe + asideMarker + "-" + hex.EncodeToString(b), nil
}

// AsideFiles are the files earlier replaces of exe left beside it: aside copies of a
// running exe (<exe>.old, <exe>.old-<id>) and temp files (<exe>.new-<id>).
func AsideFiles(exe string) []string {
	dir, base := filepath.Dir(exe), filepath.Base(exe)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		n := e.Name()
		rest, ok := strings.CutPrefix(n, base)
		if !ok || e.IsDir() {
			continue
		}
		if rest == asideMarker || strings.HasPrefix(rest, asideMarker+"-") || strings.HasPrefix(rest, tmpMarker) {
			out = append(out, filepath.Join(dir, n))
		}
	}
	return out
}

// SweepAside removes exe's aside and temp files that nothing holds open any more (one a
// process still runs stays until a later sweep), and returns those it removed.
func SweepAside(exe string) []string {
	var removed []string
	for _, p := range AsideFiles(exe) {
		if err := os.Remove(p); err == nil || errors.Is(err, os.ErrNotExist) {
			removed = append(removed, p)
		}
	}
	return removed
}
