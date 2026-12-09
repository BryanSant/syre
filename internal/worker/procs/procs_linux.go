//go:build linux

package procs

import (
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/procstat"
)

var (
	bootOnce sync.Once
	bootAt   time.Time
)

// bootTime is btime from /proc/stat: /proc/<pid>/stat gives start times relative to it.
func bootTime() time.Time {
	bootOnce.Do(func() { bootAt = procstat.BootTime("/proc") })
	return bootAt
}

func osTable() ([]Proc, error) { return readProc("/proc", bootTime(), uint64(os.Getpagesize())) }

// readProc reads root/<pid>/stat for every process.
func readProc(root string, boot time.Time, pageSize uint64) ([]Proc, error) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	out := make([]Proc, 0, len(ents))
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		st, err := procstat.Read(root, pid)
		if err != nil {
			continue // exited meanwhile
		}
		out = append(out, procOf(pid, st, boot, pageSize))
	}
	return out, nil
}

// procOf is the process a /proc/<pid>/stat line describes.
func procOf(pid int, st procstat.Stat, boot time.Time, pageSize uint64) Proc {
	p := Proc{PID: pid, Name: st.Comm, PPID: st.PPID, CPU: st.CPU(), Start: st.Start(boot)}
	if st.TTY > 0 {
		p.TTY = uint64(st.TTY)
	}
	if st.RSSPages > 0 {
		p.RSS = uint64(st.RSSPages) * pageSize
	}
	return p
}
