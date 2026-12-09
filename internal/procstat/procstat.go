// Package procstat parses Linux's /proc/<pid>/stat and /proc/stat, the one
// reading of the process table the hub, syred and the desktop app share.
package procstat

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

// ClockTicks is USER_HZ, the unit of the stat times: 100 on every Linux Syre runs on.
const ClockTicks = 100

// Stat is what Syre reads from a /proc/<pid>/stat line: "pid (comm) state ppid pgrp
// session tty_nr tpgid flags minflt cminflt majflt cmajflt utime stime cutime cstime
// priority nice num_threads itrealvalue starttime vsize rss …".
type Stat struct {
	PID   int
	Comm  string // may hold spaces and parentheses
	State byte   // 'R', 'S', 'Z', …
	PPID  int
	PGID  int
	TTY   int64 // tty_nr; 0 without a controlling terminal
	TPGID int   // the terminal's foreground process group; -1 without one
	// UTime and STime are the user and system CPU time, in clock ticks.
	UTime, STime int64
	// StartTicks is the start time, in clock ticks after boot.
	StartTicks uint64
	// RSSPages is the resident set in pages; 0 when the line stops before it.
	RSSPages int64
}

// Parse reads one /proc/<pid>/stat line; false when it is malformed or stops
// before the start time.
func Parse(raw []byte) (Stat, bool) {
	open := bytes.IndexByte(raw, '(')
	end := bytes.LastIndexByte(raw, ')')
	if open < 0 || end < open {
		return Stat{}, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw[:open])))
	if err != nil {
		return Stat{}, false
	}
	f := strings.Fields(string(raw[end+1:])) // f[0] is field 3, state
	if len(f) < 20 || len(f[0]) != 1 {
		return Stat{}, false
	}
	s := Stat{PID: pid, Comm: string(raw[open+1 : end]), State: f[0][0]}
	s.PPID, _ = strconv.Atoi(f[1])
	s.PGID, _ = strconv.Atoi(f[2])
	s.TTY, _ = strconv.ParseInt(f[4], 10, 64)
	s.TPGID, _ = strconv.Atoi(f[5])
	s.UTime, _ = strconv.ParseInt(f[11], 10, 64)
	s.STime, _ = strconv.ParseInt(f[12], 10, 64)
	if s.StartTicks, err = strconv.ParseUint(f[19], 10, 64); err != nil {
		return Stat{}, false
	}
	if len(f) > 21 {
		s.RSSPages, _ = strconv.ParseInt(f[21], 10, 64)
	}
	return s, true
}

// Exited reports a zombie or dead process: it has exited and waits to be reaped.
func (s Stat) Exited() bool { return s.State == 'Z' || s.State == 'X' }

// CPU is the process's user plus system CPU time.
func (s Stat) CPU() time.Duration {
	return time.Duration(s.UTime+s.STime) * time.Second / ClockTicks
}

// Start is when the process started, given the boot time; zero when boot is.
func (s Stat) Start(boot time.Time) time.Time {
	if boot.IsZero() {
		return time.Time{}
	}
	return boot.Add(time.Duration(s.StartTicks) * time.Second / ClockTicks)
}

// ErrMalformed is the error of a stat file Parse cannot read.
var ErrMalformed = errors.New("malformed /proc stat")

// Read reads and parses root/<pid>/stat (root is "/proc" outside tests).
func Read(root string, pid int) (Stat, error) {
	raw, err := os.ReadFile(root + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return Stat{}, err
	}
	s, ok := Parse(raw)
	if !ok {
		return Stat{}, ErrMalformed
	}
	return s, nil
}

// BootTime is the btime line of root/stat (the system's /proc/stat): the boot
// time the per-process start times count from. Zero when it cannot be read.
func BootTime(root string) time.Time {
	raw, err := os.ReadFile(root + "/stat")
	if err != nil {
		return time.Time{}
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return time.Unix(n, 0)
			}
		}
	}
	return time.Time{}
}
