//go:build windows

package shells

import (
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/worker/procs"
)

// ntSource reads the process table with one NtQuerySystemInformation call
// (internal/worker/procs): pid, parent, image name, start time, CPU and I/O for every
// process, whoever owns it, without opening a handle to any. A Toolhelp snapshot carries
// no start time, and reading it per process needs a handle the OS may refuse (another
// user's or a protected process): such a shell's start then read as zero, and its age as
// two thousand years. Only the command line needs a handle (Argv). Windows has no
// process groups.
type ntSource struct{}

// OSSource returns the process table of this machine.
func OSSource() Source { return ntSource{} }

func (ntSource) Snapshot() ([]Proc, error) {
	list, err := procs.ReadTable()
	if err != nil {
		return nil, err
	}
	out := make([]Proc, 0, len(list))
	for _, p := range list {
		out = append(out, Proc{PID: p.PID, PPID: p.PPID, Name: p.Name, Start: p.Start,
			CPU: p.CPU, CPUKnown: true, IO: p.IO, IOKnown: p.IOKnown})
	}
	return out, nil
}

// Details has nothing to add: the table carries it all.
func (ntSource) Details(*Proc) {}

// Argv is pid's command line, split the way the C runtime does (running.ProcessArgv).
func (ntSource) Argv(pid int) []string { return running.ProcessArgv(pid) }
