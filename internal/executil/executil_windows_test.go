//go:build windows

package executil

import (
	"context"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestCommandHidesWindow(t *testing.T) {
	cmd := Command("git", "status")
	if cmd.SysProcAttr == nil {
		t.Fatal("expected SysProcAttr to be set")
	}
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("expected CREATE_NO_WINDOW, got 0x%x", cmd.SysProcAttr.CreationFlags)
	}
	if cmd.SysProcAttr.CreationFlags&windows.DETACHED_PROCESS != 0 {
		t.Fatalf("DETACHED_PROCESS must not be set, got 0x%x", cmd.SysProcAttr.CreationFlags)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Fatal("expected HideWindow=true")
	}
}

func TestCommandContextHidesWindow(t *testing.T) {
	cmd := CommandContext(context.Background(), "git", "status")
	if cmd.SysProcAttr == nil {
		t.Fatal("expected SysProcAttr to be set")
	}
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("expected CREATE_NO_WINDOW, got 0x%x", cmd.SysProcAttr.CreationFlags)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Fatal("expected HideWindow=true")
	}
}

func TestCommandNoConsoleOmitsHideWindow(t *testing.T) {
	cmd := CommandNoConsole("code.cmd", ".")
	if cmd.SysProcAttr == nil {
		t.Fatal("expected SysProcAttr to be set")
	}
	if cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("expected CREATE_NO_WINDOW, got 0x%x", cmd.SysProcAttr.CreationFlags)
	}
	if cmd.SysProcAttr.HideWindow {
		t.Fatal("expected HideWindow=false for CommandNoConsole")
	}
}

func TestHideWindowPreservesOtherFlagsAndClearsDetached(t *testing.T) {
	cmd := exec.Command("cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS | windows.CREATE_BREAKAWAY_FROM_JOB,
	}
	HideWindow(cmd)
	flags := cmd.SysProcAttr.CreationFlags
	if flags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatalf("expected CREATE_NO_WINDOW, got 0x%x", flags)
	}
	if flags&windows.DETACHED_PROCESS != 0 {
		t.Fatalf("expected DETACHED_PROCESS to be cleared, got 0x%x", flags)
	}
	if flags&windows.CREATE_NEW_PROCESS_GROUP == 0 {
		t.Fatalf("expected CREATE_NEW_PROCESS_GROUP to be preserved, got 0x%x", flags)
	}
	if flags&windows.CREATE_BREAKAWAY_FROM_JOB == 0 {
		t.Fatalf("expected CREATE_BREAKAWAY_FROM_JOB to be preserved, got 0x%x", flags)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Fatal("expected HideWindow=true")
	}
}
