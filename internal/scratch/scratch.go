// Package scratch is where Syre makes its temporary files and directories: MkdirTemp and
// CreateTemp in place of os.MkdirTemp and os.CreateTemp.
//
// A syred owns one directory per run (Own) under a parent only its identity uses, and
// everything it makes goes there. Each operation removes what it made on every return
// path; what an operation could not remove (a syred killed, crashed or stopped mid-probe,
// an agent that still held a file open on Windows) is removed by the next run's Own,
// which removes exactly the directories of earlier runs of the same identity and never
// touches another process's files. Without Own (the hub, the CLI, tests), Dir is the
// OS's temporary directory.
package scratch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/BryanSant/syre/internal/executil"
)

// runPrefix starts the name of a run's directory under the parent: run-<pid>.
const runPrefix = "run-"

// owned is this run's directory once Own made it.
var owned atomic.Pointer[string]

// Dir is the directory MkdirTemp and CreateTemp make things in: this run's own (Own),
// else /var/tmp on Unix (on disk; /tmp is often RAM-backed), else the OS's temp dir.
func Dir() string {
	if d := owned.Load(); d != nil {
		return *d
	}
	return osDir()
}

func osDir() string {
	// /var/tmp only on Unix: on Windows "/var/tmp" resolves to a drive-relative path
	// (C:\var\tmp may even exist) that git cannot use.
	if runtime.GOOS == "windows" {
		return os.TempDir()
	}
	if fi, err := os.Stat("/var/tmp"); err == nil && fi.IsDir() {
		return "/var/tmp"
	}
	return os.TempDir()
}

// MkdirTemp makes a new directory in Dir, named by pattern as os.MkdirTemp names it.
func MkdirTemp(pattern string) (string, error) { return os.MkdirTemp(Dir(), pattern) }

// CreateTemp creates a new file in Dir, named by pattern as os.CreateTemp names it.
func CreateTemp(pattern string) (*os.File, error) { return os.CreateTemp(Dir(), pattern) }

// Own makes a directory of this run's own under parent the Dir of everything made from
// then on, and first removes the directories under parent of earlier runs whose process
// is gone. parent must be one only this process's identity uses (syred: its state
// directory's tmp/<machine id>): a run whose process still runs (a syred handing over to
// its update) keeps its directory, and nothing else under parent is touched. It returns
// how many directories it removed; one it could not remove is in the error, and the run
// goes on with its own.
func Own(parent string) (int, error) {
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return 0, err
	}
	self := os.Getpid()
	removed := 0
	var errs []error
	for _, e := range entries {
		pid, ok := runPID(e.Name())
		if !ok || !e.IsDir() || pid != self && executil.ProcessAlive(pid) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(parent, e.Name())); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	dir := filepath.Join(parent, runPrefix+strconv.Itoa(self))
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return removed, errors.Join(append(errs, err)...)
	}
	owned.Store(&dir)
	if len(errs) > 0 {
		return removed, fmt.Errorf("remove an earlier run's temporary files: %w", errors.Join(errs...))
	}
	return removed, nil
}

// Release removes this run's directory (a clean stop) and makes Dir the OS's again.
// What it cannot remove (a file a process still holds open on Windows) the next run's
// Own removes.
func Release() error {
	d := owned.Swap(nil)
	if d == nil {
		return nil
	}
	return os.RemoveAll(*d)
}

// runPID is the process id a run directory's name holds.
func runPID(name string) (int, bool) {
	s, ok := strings.CutPrefix(name, runPrefix)
	if !ok {
		return 0, false
	}
	pid, err := strconv.Atoi(s)
	return pid, err == nil && pid > 0
}
