//go:build linux

package observe

import (
	"errors"
	"io/fs"

	"github.com/BryanSant/syre/internal/procstat"
)

// procRoot is where procGone reads the process table (tests point it at a fake /proc).
var procRoot = "/proc"

// procGone reports that pid has exited: no /proc/<pid>/stat, or a zombie. stat stays
// readable for a process that hides its cwd and fd (a non-dumpable one), so
// this is a cheap check that needs no full process listing.
func procGone(pid int) bool {
	st, err := procstat.Read(procRoot, pid)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return st.Exited()
}
