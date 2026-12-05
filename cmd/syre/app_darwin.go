package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/BryanSant/syre/internal/desktop"
	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/syrehome"
)

// macApp is Syre.app when it is installed and Syre uses the default home: Launch
// Services starts the app without this process's environment, so it always signs in to
// the default home's hub.
func macApp(dir string) (string, bool) {
	if syrehome.Overridden() {
		return "", false
	}
	l, err := setup.DefaultLayout("darwin", dir)
	if err != nil {
		return "", false
	}
	if _, err := os.Stat(filepath.Join(l.AppDir, "Contents", "Info.plist")); err != nil {
		return "", false
	}
	return l.AppDir, true
}

// startDesktopApp opens Syre.app, which signs its window in (tests replace it). A deep
// link goes to it as syre://open<path> (launcher.m reads only the allowed ones).
var startDesktopApp = func(dir, path string) (bool, error) {
	app, ok := macApp(dir)
	if !ok {
		return false, nil
	}
	args := []string{app}
	if desktop.DeepLink(path) != "" {
		args = []string{"-a", app, setup.URLScheme + "://open" + path}
	}
	if err := exec.Command("open", args...).Run(); err != nil {
		return false, err
	}
	return true, nil
}

// runAppWindow hands over to Syre.app: on macOS the window is Syre.app's own.
func runAppWindow(_ context.Context, _ io.Writer, dir string) error {
	started, err := startDesktopApp(dir, "")
	if started {
		return nil
	}
	if err != nil {
		return err
	}
	return errNoWebView
}

func quitRunningApp(string) {}

// refreshAppHost brings the app host setup does not install itself up to date (none
// here: the window is Syre.app, which setup writes, or a browser).
func refreshAppHost(string) string { return "" }
