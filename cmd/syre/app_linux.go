package main

import (
	"context"
	"io"
	"io/fs"
	"os"
	"runtime"
	"syscall"
)

// On Linux the app's window is cmd/syre-app, a separate binary syre embeds: it loads
// WebKitGTK through purego, which links it dynamically, and syre stays static.
// `syre app` writes it to <home>/app/syre-app and execs it.

// linuxAppName is this architecture's host in linuxApp.
var linuxAppName = "linuxapp/syre-app-linux-" + runtime.GOARCH

// hasDisplay reports whether a graphical session is there to show a window in.
func hasDisplay() bool { return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" }

// desktopAppAvailable reports whether this machine can show the app's window: syre
// carries the host, and there is a display. (The host itself falls back to the browser
// when WebKitGTK is missing.)
func desktopAppAvailable(string) bool {
	st, err := fs.Stat(linuxApp, linuxAppName)
	return err == nil && st.Size() > 0 && hasDisplay()
}

// execHost replaces this process with the host (tests replace it).
var execHost = func(path string, args []string) error { return syscall.Exec(path, args, os.Environ()) }

// runAppWindow writes the embedded host to <dir>/app/syre-app and execs it, so the
// window's process is the one the launcher started.
func runAppWindow(_ context.Context, _ io.Writer, dir string) error {
	bin, err := linuxApp.ReadFile(linuxAppName)
	if err != nil || len(bin) == 0 || !hasDisplay() {
		return errNoWebView
	}
	path, err := installAppHost(dir, bin)
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	return execHost(path, []string{path, "--syre", self})
}

func quitRunningApp(string) {}

// refreshAppHost writes this build's app host to <dir>/app/syre-app (installAppHost),
// which `syre app` otherwise does only when the window is next opened, and returns its
// path ("" when this syre carries none). A host still running the previous one then
// runs a replaced file, which setup reports.
func refreshAppHost(dir string) string {
	bin, err := linuxApp.ReadFile(linuxAppName)
	if err != nil || len(bin) == 0 {
		return ""
	}
	path, err := installAppHost(dir, bin)
	if err != nil {
		return ""
	}
	return path
}
