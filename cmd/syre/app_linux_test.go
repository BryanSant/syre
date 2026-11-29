package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestRunAppWindowExecsTheHost(t *testing.T) {
	dir := t.TempDir()
	var gotPath string
	var gotArgs []string
	oldExec, oldName := execHost, linuxAppName
	t.Cleanup(func() { execHost, linuxAppName = oldExec, oldName })
	execHost = func(path string, args []string) error { gotPath, gotArgs = path, args; return nil }
	// README.md stands in for the host, which a test build may not embed.
	linuxAppName = "linuxapp/README.md"

	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", "")
	if desktopAppAvailable(dir) {
		t.Error("available without a display")
	}
	if err := runAppWindow(context.Background(), io.Discard, dir); !errors.Is(err, errNoWebView) {
		t.Errorf("no display: %v", err)
	}

	t.Setenv("DISPLAY", ":0")
	if !desktopAppAvailable(dir) {
		t.Error("not available with a display")
	}
	if err := runAppWindow(context.Background(), io.Discard, dir); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "app", "syre-app")
	self, _ := os.Executable()
	if gotPath != want || len(gotArgs) != 3 || gotArgs[0] != want || gotArgs[1] != "--syre" || gotArgs[2] != self {
		t.Errorf("exec %q %q", gotPath, gotArgs)
	}
	readme, _ := linuxApp.ReadFile("linuxapp/README.md")
	if b, _ := os.ReadFile(want); string(b) != string(readme) {
		t.Error("the host was not written")
	}

	linuxAppName = "linuxapp/syre-app-linux-none"
	if desktopAppAvailable(dir) {
		t.Error("available without an embedded host")
	}
	if err := runAppWindow(context.Background(), io.Discard, dir); !errors.Is(err, errNoWebView) {
		t.Errorf("no host: %v", err)
	}
}
