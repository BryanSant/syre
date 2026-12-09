//go:build linux

package guard

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/BryanSant/syre/internal/procstat"
)

// listProcs lists every process from /proc/<pid>/stat.
func listProcs() ([]procInfo, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	out := make([]procInfo, 0, len(entries))
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		st, err := procstat.Read("/proc", pid)
		if err != nil {
			continue
		}
		out = append(out, procInfo{pid: pid, ppid: st.PPID, pgid: st.PGID, start: st.StartTicks})
	}
	return out, nil
}

// pidsRSS sums the resident memory of pids.
func pidsRSS(pids []int) uint64 {
	page := uint64(os.Getpagesize())
	var total uint64
	for _, pid := range pids {
		statm, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
		if err != nil {
			continue
		}
		if sf := strings.Fields(string(statm)); len(sf) >= 2 {
			if pages, err := strconv.ParseUint(sf[1], 10, 64); err == nil {
				total += pages * page
			}
		}
	}
	return total
}
