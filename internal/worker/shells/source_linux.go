//go:build linux

package shells

import (
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/procstat"
)

// procSource reads /proc: no process spawned per tick.
type procSource struct {
	root string
	boot time.Time
}

// OSSource returns the process table of this machine.
func OSSource() Source { return &procSource{root: "/proc"} }

// ProcSourceAt reads the process table from a /proc laid out at root (tests).
func ProcSourceAt(root string) Source { return &procSource{root: root} }

func (s *procSource) bootTime() time.Time {
	if s.boot.IsZero() {
		s.boot = procstat.BootTime(s.root)
	}
	return s.boot
}

func (s *procSource) Snapshot() ([]Proc, error) {
	ents, err := os.ReadDir(s.root)
	if err != nil {
		return nil, err
	}
	boot := s.bootTime()
	out := make([]Proc, 0, len(ents))
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		st, err := procstat.Read(s.root, pid)
		if err != nil {
			continue // exited meanwhile
		}
		out = append(out, procOf(pid, st, boot))
	}
	return out, nil
}

// procOf is the process a /proc/<pid>/stat line describes.
func procOf(pid int, st procstat.Stat, boot time.Time) Proc {
	p := Proc{PID: pid, Name: st.Comm, Zombie: st.Exited(), PPID: st.PPID, PGID: st.PGID,
		CPU: st.CPU(), CPUKnown: true, Start: st.Start(boot)}
	if st.TPGID > 0 {
		p.TPGID = st.TPGID
	}
	return p
}

// Details reads /proc/<pid>/io: rchar + wchar count every read and write syscall
// (files, pipes, sockets, terminals), so a command talking to a remote service shows.
func (s *procSource) Details(p *Proc) {
	raw, err := os.ReadFile(s.root + "/" + strconv.Itoa(p.PID) + "/io")
	if err != nil {
		return // exited, or another user's process
	}
	if io, ok := parseIO(raw); ok {
		p.IO, p.IOKnown = io, true
	}
}

// parseIO sums rchar and wchar of a /proc/<pid>/io file.
func parseIO(raw []byte) (uint64, bool) {
	var sum uint64
	n := 0
	for line := range strings.SplitSeq(string(raw), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || (k != "rchar" && k != "wchar") {
			continue
		}
		x, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return 0, false
		}
		sum += x
		n++
	}
	return sum, n == 2
}

func (s *procSource) Argv(pid int) []string {
	raw, err := os.ReadFile(s.root + "/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil || len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
}
