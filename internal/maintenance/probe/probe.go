// Package probe measures what maintenance checks look at (docs/design/maintenance.md):
// a filesystem's free space, the certificate a TLS server presents, the newest `syre
// backup` archive in a directory, and the security updates a Linux machine's package
// manager has pending. Both sides use it: the hub for what it measures itself (its own
// disk, a TLS server probed from the hub, its backups) and syred for what a machine
// measures. It only reads: nothing here changes a host, and nothing needs root.
//
// It knows nothing of the hub or the daemon; the measurements are protocol types so
// they cross the link as they are.
package probe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// DefaultDiskPath is the filesystem a disk check measures when it names none: the root
// on Linux and macOS, the system drive on Windows.
func DefaultDiskPath() string {
	if runtime.GOOS == "windows" {
		if d := os.Getenv("SystemDrive"); d != "" {
			return d + `\`
		}
		return `C:\`
	}
	return "/"
}

// Disk measures the filesystem holding path ("" DefaultDiskPath).
func Disk(path string) (protocol.DiskMeasure, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultDiskPath()
	}
	total, free, err := diskSpace(path)
	if err != nil {
		return protocol.DiskMeasure{}, err
	}
	return protocol.DiskMeasure{Path: path, TotalBytes: total, FreeBytes: free}, nil
}

// Archive names: `syre backup` writes syre-backup-<UTC time>.tar.gz (internal/backup).
const (
	archivePrefix = "syre-backup-"
	archiveSuffix = ".tar.gz"
	archiveTime   = "20060102T150405Z"
)

// ArchiveTime is when the `syre backup` archive named name was written (ok false: name is
// not one).
func ArchiveTime(name string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(name, archivePrefix)
	if !ok {
		return time.Time{}, false
	}
	stamp, ok := strings.CutSuffix(rest, archiveSuffix)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(archiveTime, stamp)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// ErrNoArchive: the directory holds no `syre backup` archive.
var ErrNoArchive = errors.New("no syre backup archive")

// Archives finds the newest `syre backup` archive in dir, by the time in its name. A
// directory without one answers the measure (Archives 0) and ErrNoArchive.
func Archives(dir string) (protocol.BackupMeasure, error) {
	m := protocol.BackupMeasure{Dir: dir}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return m, err
	}
	type found struct {
		name string
		at   time.Time
	}
	var all []found
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		if at, ok := ArchiveTime(e.Name()); ok {
			all = append(all, found{e.Name(), at})
		}
	}
	m.Archives = len(all)
	if len(all) == 0 {
		return m, ErrNoArchive
	}
	newest := slices.MaxFunc(all, func(a, b found) int { return a.at.Compare(b.at) })
	m.Newest, m.At = newest.name, newest.at
	return m, nil
}

// CleanDir reports whether dir is an absolute path (where an archive check looks).
func CleanDir(dir string) bool {
	return dir != "" && filepath.IsAbs(dir)
}

// Deadline bounds one measurement on either side.
const Deadline = 2 * time.Minute

// Context bounds ctx by Deadline.
func Context(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, Deadline)
}
