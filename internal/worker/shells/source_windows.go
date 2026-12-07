//go:build windows

package shells

import (
	"unsafe"

	"golang.org/x/sys/windows"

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

// Argv reads the command line with NtQueryInformationProcess
// (ProcessCommandLineInformation, Windows 8.1+) and splits it the way the C runtime does.
func (ntSource) Argv(pid int) []string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h)
	buf := make([]byte, 4096)
	for range 3 {
		var n uint32
		err = windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(&buf[0]), uint32(len(buf)), &n)
		if err == nil {
			break
		}
		if int(n) <= len(buf) {
			return nil
		}
		buf = make([]byte, n)
	}
	if err != nil {
		return nil
	}
	us := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0]))
	if us.Buffer == nil || us.Length == 0 {
		return nil
	}
	line := windows.UTF16ToString(unsafe.Slice(us.Buffer, us.Length/2))
	argv, err := windows.DecomposeCommandLine(line)
	if err != nil {
		return []string{line}
	}
	return argv
}
