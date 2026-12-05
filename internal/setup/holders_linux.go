//go:build linux

package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// FileHolders names this user's processes that have path, or a file under it, open or
// as their working directory (/proc/<pid>/fd and cwd).
func FileHolders(path string) []string {
	path = filepath.Clean(path)
	under := func(p string) bool {
		p = strings.TrimSuffix(p, " (deleted)")
		return p == path || strings.HasPrefix(p, path+string(filepath.Separator))
	}
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range ents {
		pid, err := strconv.Atoi(d.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		dir := filepath.Join("/proc", d.Name())
		holds := false
		if cwd, err := os.Readlink(filepath.Join(dir, "cwd")); err == nil && under(cwd) {
			holds = true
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
		name := ""
		if comm, err := os.ReadFile(filepath.Join(dir, "comm")); err == nil {
			name = strings.TrimSpace(string(comm))
		}
		if name != "" {
			out = append(out, fmt.Sprintf("%s (pid %d)", name, pid))
		} else {
			out = append(out, fmt.Sprintf("pid %d", pid))
		}
	}
	sort.Strings(out)
	return out
}
