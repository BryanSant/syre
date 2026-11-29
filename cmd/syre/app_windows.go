package main

import (
	"context"
	"io"
)

// desktopAppAvailable reports whether this machine can show the app's window.
// TODO(SYR-MAZXQ): the WebView2 runtime is installed.
func desktopAppAvailable(string) bool { return false }

// runAppWindow shows Syre in a WebView2 window until it is closed.
// TODO(SYR-MAZXQ): the WebView2 host.
func runAppWindow(context.Context, io.Writer, string) error { return errNoWebView }
