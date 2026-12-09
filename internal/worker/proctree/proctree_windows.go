//go:build windows

package proctree

import (
	"fmt"
	"slices"

	"golang.org/x/sys/windows"

	"github.com/BryanSant/syre/internal/worker/procs"
)

var (
	ntdll            = windows.NewLazySystemDLL("ntdll.dll")
	procNtSuspendPro = ntdll.NewProc("NtSuspendProcess")
	procNtResumePro  = ntdll.NewProc("NtResumeProcess")
)

func suspend(pid int) error { return eachInTree(pid, procNtSuspendPro) }

func resume(pid int) error { return eachInTree(pid, procNtResumePro) }

// eachInTree applies an NtSuspendProcess-style call to pid and all its descendants.
func eachInTree(pid int, call *windows.LazyProc) error {
	if err := call.Find(); err != nil {
		return err
	}
	pids, err := tree(uint32(pid))
	if err != nil {
		return err
	}
	var firstErr error
	done := 0
	for _, p := range pids {
		h, err := windows.OpenProcess(windows.PROCESS_SUSPEND_RESUME, false, p)
		if err != nil {
			if firstErr == nil && p == uint32(pid) {
				firstErr = err
			}
			continue
		}
		r, _, _ := call.Call(uintptr(h))
		_ = windows.CloseHandle(h)
		if r != 0 && firstErr == nil {
			firstErr = fmt.Errorf("%s(%d): NTSTATUS 0x%x", call.Name, p, r)
			continue
		}
		done++
	}
	if done == 0 {
		if firstErr != nil {
			return firstErr
		}
		return ErrNoProcess
	}
	return nil
}

// readTable is the process table; tests replace it.
var readTable = procs.ReadTable

// tree returns root and every descendant process id (parents before children). Descent
// is by parent PID checked against start times (procs.Children), so a process whose
// parent's PID was reused by one of root's descendants is not frozen with them.
func tree(root uint32) ([]uint32, error) {
	table, err := readTable()
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(table, func(p procs.Proc) bool { return p.PID == int(root) }) {
		return nil, ErrNoProcess
	}
	children := procs.Children(table)
	out := []uint32{root}
	seen := map[uint32]bool{root: true}
	for i := 0; i < len(out); i++ {
		for _, c := range children[int(out[i])] {
			if !seen[uint32(c)] {
				seen[uint32(c)] = true
				out = append(out, uint32(c))
			}
		}
	}
	return out, nil
}
