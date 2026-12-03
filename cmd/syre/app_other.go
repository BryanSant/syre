//go:build !darwin && !linux && !windows

package main

import (
	"context"
	"io"
)

func desktopAppAvailable(string) bool { return false }

func runAppWindow(context.Context, io.Writer, string) error { return errNoWebView }

func quitRunningApp(string) {}
