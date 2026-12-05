package main

import (
	"context"
	"errors"
	"io"

	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/spf13/cobra"
)

// syre app (SYR-MAZXQ): Syre's desktop app, the hub's web UI in its own window in the
// web engine the OS ships (WKWebView, WebView2, WebKitGTK), signed in by
// `syre open --json`. The launcher runs it; `syre open` starts it when it is installed.
// Without a web view it falls back to a Chromium-family app window, then the default
// browser. docs/design/desktop-app.md has the details.

// errNoWebView: this machine can't show the app's window (no web view, no display).
var errNoWebView = errors.New("no web view")

func newAppCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "app",
		Short: "Open Syre in its own window",
		Long: "Open Syre in its own window, signed in: the desktop app the launcher runs. It uses\n" +
			"the web engine the OS ships (WKWebView on macOS, WebView2 on Windows, WebKitGTK on\n" +
			"Linux), and without one opens a browser's app window or the default browser.\n" +
			"Run again, it brings the window forward.",
		Args: openArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runApp(cmd.Context(), cmd.OutOrStdout())
		},
	}
}

func runApp(ctx context.Context, out io.Writer) error {
	dir, err := configDir()
	if err != nil {
		return err
	}
	// WebView2 and its helper processes inherit the working directory.
	syrehome.LeaveHome(dir)
	// It blocks while the window is open (Windows, Linux) or hands over to Syre.app
	// (macOS).
	err = runAppWindow(ctx, out, dir)
	if errors.Is(err, errNoWebView) {
		return runOpen(ctx, out, openOptions{fallback: true})
	}
	return err
}
