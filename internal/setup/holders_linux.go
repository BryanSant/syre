//go:build linux

package setup

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// FileHolders names this user's processes that have path, or a file under it, open or
// as their working directory (/proc/<pid>/fd and /proc/<pid>/cwd; another user's
// processes cannot be read and are not reported). Linux deletes an open file or a
// process's working directory anyway, so this only explains an unusual failure.
func FileHolders(path string) []Holder {
	path = filepath.Clean(path)
	under := func(p string) bool {
		p = strings.TrimSuffix(p, " (deleted)")
		return p == path || strings.HasPrefix(p, path+string(filepath.Separator))
	}
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []Holder
	for _, d := range ents {
		pid, err := strconv.Atoi(d.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		dir := filepath.Join("/proc", d.Name())
		h := Holder{PID: pid}
		holds := false
		if cwd, err := os.Readlink(filepath.Join(dir, "cwd")); err == nil && under(cwd) {
			holds, h.Cwd = true, true
		}
		if fds, err := os.ReadDir(filepath.Join(dir, "fd")); err == nil && !holds {
			for _, fd := range fds {
				if t, err := os.Readlink(filepath.Join(dir, "fd", fd.Name())); err == nil && under(t) {
					holds = true
					break
				}
			}
		}
		if !holds {
			continue
		}
		if comm, err := os.ReadFile(filepath.Join(dir, "comm")); err == nil {
			h.Name = strings.TrimSpace(string(comm))
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out
}
