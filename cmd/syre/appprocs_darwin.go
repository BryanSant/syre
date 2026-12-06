package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/setup"
	"golang.org/x/sys/unix"
)

// appProcesses are this user's running Syre.app: the processes whose executable is
// Syre.app's launcher in appDir (the install's own Syre.app; it always shows the
// default home's hub).
func appProcesses(_, appDir string) []setup.Proc {
	if appDir == "" {
		return nil
	}
	launcher := filepath.Join(appDir, "Contents", "MacOS", setup.MacLauncherName)
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	if err != nil {
		return nil
	}
	var out []setup.Proc
	for _, kp := range procs {
		pid := int(kp.Proc.P_pid)
		if pid <= 0 || pid == os.Getpid() || execPath(pid) != launcher {
			continue
		}
		start, err := running.ProcessStart(pid)
		if err != nil {
			continue
		}
		out = append(out, setup.Proc{PID: pid, Start: start, What: "Syre.app"})
	}
	return out
}

// execPath is the executable pid was started from (kern.procargs2: argc, then the
// path), "" when it cannot be read.
func execPath(pid int) string {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return ""
	}
	rest := raw[4:]
	if i := bytes.IndexByte(rest, 0); i > 0 {
		return string(rest[:i])
	}
	return ""
}

// quitAppProcess asks Syre.app to quit with SIGTERM (AppKit then terminates it): the
// tray helper quits it through NSRunningApplication, which a process without AppKit
// cannot use, and an Apple Event would need the user's permission to control it.
func quitAppProcess(_ string, p setup.Proc) error {
	if err := syscall.Kill(p.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
