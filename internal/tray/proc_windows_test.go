//go:build windows

package tray

import (
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestHideWindowAndDetachFlags(t *testing.T) {
	t.Run("hideWindow then detach", func(t *testing.T) {
		cmd := exec.Command("cmd.exe")
		hideWindow(cmd)
		detach(cmd)
		flags := cmd.SysProcAttr.CreationFlags
		if flags&windows.CREATE_NO_WINDOW == 0 {
			t.Fatalf("expected CREATE_NO_WINDOW, got 0x%x", flags)
		}
		if flags&windows.CREATE_NEW_PROCESS_GROUP == 0 {
			t.Fatalf("expected CREATE_NEW_PROCESS_GROUP, got 0x%x", flags)
		}
		if flags&windows.DETACHED_PROCESS != 0 {
			t.Fatalf("DETACHED_PROCESS must not be combined with CREATE_NO_WINDOW, got 0x%x", flags)
		}
		if !cmd.SysProcAttr.HideWindow {
			t.Fatal("expected HideWindow=true")
		}
	})

	t.Run("detach then hideWindow", func(t *testing.T) {
		cmd := exec.Command("cmd.exe")
		detach(cmd)
		hideWindow(cmd)
		flags := cmd.SysProcAttr.CreationFlags
		if flags&windows.CREATE_NO_WINDOW == 0 {
			t.Fatalf("expected CREATE_NO_WINDOW, got 0x%x", flags)
		}
		if flags&windows.DETACHED_PROCESS != 0 {
			t.Fatalf("DETACHED_PROCESS must be cleared by hideWindow, got 0x%x", flags)
		}
	})

	t.Run("detach alone", func(t *testing.T) {
		cmd := exec.Command("cmd.exe")
		detach(cmd)
		flags := cmd.SysProcAttr.CreationFlags
		want := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS)
		if flags != want {
			t.Fatalf("CreationFlags = 0x%x, want 0x%x", flags, want)
		}
		if !cmd.SysProcAttr.HideWindow {
			t.Fatal("expected HideWindow=true")
		}
	})
}
