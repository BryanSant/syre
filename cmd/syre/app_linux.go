package main

import (
	"context"
	"io"
)

// desktopAppAvailable reports whether this machine can show the app's window.
// TODO(SYR-MAZXQ): a display and the embedded WebKitGTK host.
func desktopAppAvailable(string) bool { return false }

// runAppWindow shows Syre in a WebKitGTK window until it is closed.
// TODO(SYR-MAZXQ): exec the embedded cmd/syre-app host.
func runAppWindow(context.Context, io.Writer, string) error { return errNoWebView }
