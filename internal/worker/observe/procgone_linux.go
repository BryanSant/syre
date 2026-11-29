//go:build linux

package observe

import (
	"bytes"
	"os"
	"strconv"
)

// procRoot is where procGone reads the process table (tests point it at a fake /proc).
var procRoot = "/proc"

// procGone reports that pid has exited: no /proc/<pid>/stat, or a zombie. stat stays
// readable for a process that hides its cwd and fd (cursor-agent is non-dumpable), so
// this is a cheap check that needs no full process listing.
func procGone(pid int) bool {
	raw, err := os.ReadFile(procRoot + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return os.IsNotExist(err)
	}
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 || end+2 >= len(raw) {
		return false
	}
	st := raw[end+2]
	return st == 'Z' || st == 'X'
}
