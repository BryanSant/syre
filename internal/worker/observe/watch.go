package observe

import (
	"os"
	"path/filepath"
)

// WatchDir is a directory of an agent's session store that changes when its sessions
// do: the registry watches it (and its subdirectories down to Depth) and discovers the
// source's sessions again when something in it changes, instead of polling.
type WatchDir struct {
	Path string
	// Depth is how many levels of subdirectories are watched too (0: Path alone).
	Depth int
	// Files also watches each file in the deepest watched directories, where the OS only
	// reports a directory's entries changing (macOS kqueue): status files rewritten in
	// place (claude's sessions/<pid>.json). Elsewhere a directory watch already reports
	// writes to the files in it.
	Files bool
}

// Watched is a Source whose store can be watched for changes. Sources without it are
// polled.
type Watched interface {
	WatchDirs() []WatchDir
}

// ProcExpirer is a Source that caches the process table: ExpireProcs drops the cache,
// so the next discovery sees a process that exited (the registry calls it when a live
// session's process is gone).
type ProcExpirer interface {
	ExpireProcs()
}

// dirWatcher reports changes in watched directories (and, where it watches files,
// files). Events carry the changed path: a file in a watched directory, or the
// directory itself. Implementations: fsnotify (inotify, ReadDirectoryChangesW) and,
// on macOS, kqueue on the directories alone (fsnotify's kqueue backend opens every
// file in a watched directory).
type dirWatcher interface {
	AddDir(dir string, files bool) error
	Remove(path string)
	// WatchFile watches one file for writes where directory watches don't report them
	// (macOS); elsewhere it does nothing.
	WatchFile(path string) error
	Events() <-chan string
	Errors() <-chan error
	Close() error
}

// maxWatchDirs bounds the directories one source watches; a store with more is polled.
const maxWatchDirs = 2048

// watchTree lists dir and its subdirectories down to depth (nil when dir doesn't exist),
// each with its depth below dir. It stops at limit entries (ok false).
func watchTree(dir string, depth, limit int) (out map[string]int, ok bool) {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, true
	}
	out = map[string]int{filepath.Clean(dir): 0}
	level := []string{filepath.Clean(dir)}
	for d := 1; d <= depth && len(level) > 0; d++ {
		var next []string
		for _, p := range level {
			ents, err := os.ReadDir(p)
			if err != nil {
				continue
			}
			for _, e := range ents {
				if !e.IsDir() {
					continue
				}
				sub := filepath.Join(p, e.Name())
				out[sub] = d
				next = append(next, sub)
				if len(out) > limit {
					return out, false
				}
			}
		}
		level = next
	}
	return out, true
}
