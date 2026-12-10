//go:build linux

package shells

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BryanSant/syre/internal/procstat"
)

// procSource reads /proc: no process spawned per tick.
type procSource struct {
	root string
	boot time.Time
	// netNS is this process's network namespace (MachineNS), read once.
	netNS     string
	netNSRead bool
}

// MachineNS names the machine this process runs on among those that share one process
// table: its network namespace ("net:[4026531833]"). A container given its host's
// process table and home folder (a fleet box) lists the host's processes and reads the
// host's agent session files, and the host lists the container's; each is a machine of
// its own, with its own network, and an agent process belongs to the one whose network
// it is in. "" where it cannot be read.
func MachineNS() string {
	ns, _ := os.Readlink("/proc/self/ns/net")
	return ns
}

// foreign reports a process of another machine sharing this process table (MachineNS):
// one in another network namespace, or one of this user's that cannot be inspected,
// which is what a process across a container's user namespace is. Another user's
// process cannot be inspected on any machine and is this machine's.
func (s *procSource) foreign(pid int) bool {
	if !s.netNSRead {
		s.netNS, _ = os.Readlink(s.root + "/self/ns/net")
		s.netNSRead = true
	}
	if s.netNS == "" {
		return false
	}
	dir := s.root + "/" + strconv.Itoa(pid)
	ns, err := os.Readlink(dir + "/ns/net")
	if err == nil {
		return ns != s.netNS
	}
	if !errors.Is(err, fs.ErrPermission) {
		return false // exited meanwhile
	}
	return ownedByUs(dir)
}

// ownedByUs reports whether the /proc entry at dir belongs to this process's user.
func ownedByUs(dir string) bool {
	var st syscall.Stat_t
	return syscall.Stat(dir, &st) == nil && int(st.Uid) == os.Geteuid()
}

// OSSource returns the process table of this machine: the processes of a machine that
// shares the table (a container's host, a host's containers) are left out.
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
		if s.foreign(pid) {
			continue // another machine's, in a process table it shares with this one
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
