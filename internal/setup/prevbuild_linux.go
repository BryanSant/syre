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

// PreviousBuildProcesses lists this user's processes that still run a replaced build of
// exes. A binary is replaced by renaming the new one over it, so a process of the old
// one runs a deleted file: /proc/<pid>/exe reads "<path> (deleted)".
func PreviousBuildProcesses(exes []string) []string {
	want := map[string]string{}
	for _, e := range exes {
		if e != "" {
			want[filepath.Clean(e)+" (deleted)"] = e
		}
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
		target, err := os.Readlink(filepath.Join("/proc", d.Name(), "exe"))
		if err != nil {
			continue
		}
		exe, ok := want[target]
		if !ok {
			continue
		}
		cmd, _ := os.ReadFile(filepath.Join("/proc", d.Name(), "cmdline"))
		args := strings.Fields(strings.ReplaceAll(string(cmd), "\x00", " "))
		what := filepath.Base(exe)
		if len(args) > 1 {
			what += " " + args[1]
		}
		out = append(out, fmt.Sprintf("%s (pid %d) runs the replaced %s", what, pid, exe))
	}
	sort.Strings(out)
	return out
}
