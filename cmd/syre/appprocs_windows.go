package main

import (
	"errors"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/winapp"
)

// appProcesses are the app processes of home (`syre app`): the one that owns its window
// (found by its window class, hidden windows too, so another home's window and another
// user's are never found), and any whose WebView2 browser keeps its profile in home
// (winapp.WebViewHosts): an app whose window is gone still runs, restarts WebView2 when
// it ends, and holds the home's files and the app's single-instance mutex.
func appProcesses(home, _ string) []setup.Proc {
	var pids []int
	if h := findWindow(winapp.InstanceFor(home).Class); h != 0 {
		var pid uint32
		procGetWindowThreadProcessId.Call(uintptr(h), uintptr(unsafe.Pointer(&pid)))
		if pid != 0 {
			pids = append(pids, int(pid))
		}
	}
	windowed := len(pids)
	for _, pid := range winapp.WebViewHosts(processTable(), home) {
		if !slices.Contains(pids, pid) {
			pids = append(pids, pid)
		}
	}
	var out []setup.Proc
	for i, pid := range pids {
		start, err := running.ProcessStart(pid)
		if err != nil {
			continue
		}
		what := "the Syre app window (syre.exe app)"
		if i >= windowed {
			what = "the Syre app (syre.exe app, its window gone)"
		}
		out = append(out, setup.Proc{PID: pid, Start: start, What: what})
	}
	return out
}

// processTable is this machine's processes, with the command lines of the WebView2
// ones (all winapp.WebViewHosts reads).
func processTable() []winapp.Proc {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []winapp.Proc
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		p := winapp.Proc{PID: int(e.ProcessID), Parent: int(e.ParentProcessID), Name: windows.UTF16ToString(e.ExeFile[:])}
		if strings.EqualFold(p.Name, "msedgewebview2.exe") {
			p.Argv = running.ProcessArgv(p.PID)
		}
		out = append(out, p)
	}
	return out
}

// quitAppProcess posts the window the quit the tray's Quit Syre posts (winapp.MsgQuit):
// the app saves its window state, closes WebView2 and exits.
func quitAppProcess(home string, p setup.Proc) error {
	h := findWindow(winapp.InstanceFor(home).Class)
	if h == 0 {
		return nil // gone already
	}
	var pid uint32
	procGetWindowThreadProcessId.Call(uintptr(h), uintptr(unsafe.Pointer(&pid)))
	if int(pid) != p.PID {
		return errors.New("its window now belongs to another process")
	}
	postMessage(h, winapp.MsgQuit, 0, 0)
	return nil
}
