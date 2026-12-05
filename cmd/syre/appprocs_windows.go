package main

import (
	"errors"
	"unsafe"

	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/winapp"
)

// appProcesses is the open app window of home (`syre app`): one per home and desktop
// session, found by its window class (hidden windows too), so another home's window
// and another user's are never found.
func appProcesses(home, _ string) []setup.Proc {
	h := findWindow(winapp.InstanceFor(home).Class)
	if h == 0 {
		return nil
	}
	var pid uint32
	procGetWindowThreadProcessId.Call(uintptr(h), uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return nil
	}
	start, err := running.ProcessStart(int(pid))
	if err != nil {
		return nil
	}
	return []setup.Proc{{PID: int(pid), Start: start, What: "the Syre app window (syre.exe app)"}}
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
