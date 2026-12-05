//go:build windows

package executil

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// probeTree holds a probe's processes on Windows: the child starts suspended, joins a
// fresh Job Object before it runs a single instruction (so everything it starts is in
// the job too), then resumes. Kill terminates the job and, for descendants Windows
// started outside it (packaged apps such as the Microsoft Store python alias), every
// process descended from the child by parent PID.
type probeTree struct {
	mu      sync.Mutex
	job     windows.Handle
	pid     uint32
	created uint64 // the child's creation time: guards the descendant walk against PID reuse
}

var procNtResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

func (t *probeTree) prepare(cmd *exec.Cmd) {
	NoConsole(cmd) // ensures SysProcAttr
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
}

func (t *probeTree) started(cmd *exec.Cmd) error {
	pid := uint32(cmd.Process.Pid)
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|
		windows.PROCESS_SUSPEND_RESUME|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		_ = cmd.Process.Kill()
		return fmt.Errorf("open probe process: %w", err)
	}
	defer windows.CloseHandle(h)
	t.mu.Lock()
	t.pid = pid
	t.created = processCreated(h)
	if job, err := windows.CreateJobObject(nil, nil); err == nil {
		if windows.AssignProcessToJobObject(job, h) == nil {
			t.job = job
		} else {
			_ = windows.CloseHandle(job)
		}
	}
	t.mu.Unlock()
	if err := procNtResumeProcess.Find(); err != nil {
		return err
	}
	if r, _, _ := procNtResumeProcess.Call(uintptr(h)); r != 0 {
		return fmt.Errorf("resume probe process: NTSTATUS 0x%x", r)
	}
	return nil
}

// kill terminates the child, its job and every descendant of the child.
func (t *probeTree) kill() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pid == 0 {
		return
	}
	pids := descendants(t.pid, t.created)
	if t.job != 0 {
		_ = windows.TerminateJobObject(t.job, 1)
	}
	for _, pid := range pids {
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			continue
		}
		_ = windows.TerminateProcess(h, 1)
		_ = windows.CloseHandle(h)
	}
}

// release closes the job handle. The job has no kill-on-close limit: a probe that ended
// on its own keeps whatever it started on purpose.
func (t *probeTree) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		_ = windows.CloseHandle(t.job)
		t.job = 0
	}
}

func processCreated(h windows.Handle) uint64 {
	var c, e, k, u windows.Filetime
	if err := windows.GetProcessTimes(h, &c, &e, &k, &u); err != nil {
		return 0
	}
	return uint64(c.HighDateTime)<<32 | uint64(c.LowDateTime)
}

func pidCreated(pid uint32) uint64 {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	return processCreated(h)
}

// descendants returns root (when it is still the same process) and every process
// descended from it by parent PID. A process counts as a child only when it was created
// after its parent, so a reused parent PID never pulls in strangers.
func descendants(root uint32, rootCreated uint64) []uint32 {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return []uint32{root}
	}
	defer windows.CloseHandle(snap)
	kids := map[uint32][]uint32{}
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ProcessID != e.ParentProcessID && e.ProcessID != 0 {
			kids[e.ParentProcessID] = append(kids[e.ParentProcessID], e.ProcessID)
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return []uint32{root}
	}
	out := []uint32{root}
	created := map[uint32]uint64{root: rootCreated}
	for i := 0; i < len(out) && len(out) < 4096; i++ {
		parent := out[i]
		for _, c := range kids[parent] {
			if _, seen := created[c]; seen {
				continue
			}
			ct := pidCreated(c)
			if ct == 0 || (created[parent] != 0 && ct < created[parent]) {
				continue
			}
			created[c] = ct
			out = append(out, c)
		}
	}
	return out
}
