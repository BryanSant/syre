//go:build !darwin && !linux && !windows

package main

import (
	"context"
	"io"
)

func desktopAppAvailable(string) bool { return false }

func runAppWindow(context.Context, io.Writer, string) error { return errNoWebView }

func quitRunningApp(string) {}

// refreshAppHost brings the app host setup does not install itself up to date (none
// here: the window is Syre.app, which setup writes, or a browser).
func refreshAppHost(string) string { return "" }
