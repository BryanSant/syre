//go:build windows

package launch

import (
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/BryanSant/syre/internal/executil"
)

// SetGroup starts the child in a new process group (no console Ctrl+C propagation)
// without flashing a console window.
func SetGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
	executil.HideWindow(cmd)
}

// KillGroup terminates the child and its descendants. Windows has no graceful group
// signal for console-less children (taskkill without /F only asks windowed processes to
// close, and the rest refuse), so both stages kill the tree: the soft stage is the one
// that runs while the leader is alive, and taskkill /T walks the tree from it.
func KillGroup(cmd *exec.Cmd, hard bool) {
	if cmd.Process == nil {
		return
	}
	kill := executil.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid))
	if err := kill.Run(); err != nil && hard {
		_ = cmd.Process.Kill()
	}
}

// Tree is a child's process tree, to wait for once it is killed: the child and its
// descendants as they were when TreeOf looked (a process records its parent's id even
// after the parent exits, so the descendants of an exited child are still found).
type Tree struct{ pids []uint32 }

// TreeOf is cmd's process tree.
func TreeOf(cmd *exec.Cmd) Tree {
	if cmd.Process == nil {
		return Tree{}
	}
	root := uint32(cmd.Process.Pid)
	t := Tree{pids: []uint32{root}}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return t
	}
	defer windows.CloseHandle(snap)
	children := map[uint32][]uint32{}
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err := windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ProcessID != e.ParentProcessID {
			children[e.ParentProcessID] = append(children[e.ParentProcessID], e.ProcessID)
		}
	}
	seen := map[uint32]bool{root: true}
	for i := 0; i < len(t.pids); i++ {
		for _, c := range children[t.pids[i]] {
			if !seen[c] {
				seen[c] = true
				t.pids = append(t.pids, c)
			}
		}
	}
	return t
}

// running reports whether a process of the tree has not exited.
func (t Tree) running() bool {
	for _, pid := range t.pids {
		if executil.ProcessAlive(int(pid)) {
			return true
		}
	}
	return false
}

// Kill terminates what is left of the tree: a descendant of a child that exited first
// is out of taskkill /T's reach.
func (t Tree) Kill() {
	for _, pid := range t.pids {
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
		if err != nil {
			continue
		}
		_ = windows.TerminateProcess(h, 1)
		_ = windows.CloseHandle(h)
	}
}
