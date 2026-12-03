package desktop

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/BryanSant/syre/internal/executil"
)

// Fallback opens link when no web view can start: a Chromium-family browser's app
// window (--app, no tabs or address bar; on Linux --class=syre groups it under Syre's
// icon), else the default browser. It reports which it used.
func Fallback(ctx context.Context, link string) (string, error) {
	for _, b := range appBrowsers(runtime.GOOS) {
		path, err := lookBrowser(b)
		if err != nil {
			continue
		}
		cmd := executil.CommandContextNoConsole(context.WithoutCancel(ctx), path, AppBrowserArgs(runtime.GOOS, link)...)
		if err := startDetached(cmd); err == nil {
			return filepath.Base(path) + " --app", nil
		}
	}
	if err := OpenDefault(link); err != nil {
		return "", err
	}
	return "the default browser", nil
}

// AppBrowserArgs are the arguments that open link as a Chromium app window.
func AppBrowserArgs(goos, link string) []string {
	args := []string{"--app=" + link}
	if goos == "linux" {
		args = append(args, "--class=syre")
	}
	return args
}

// appBrowsers are the Chromium-family browsers Fallback tries, in order: program names
// on PATH (Linux) or absolute paths (macOS, Windows).
func appBrowsers(goos string) []string {
	switch goos {
	case "linux":
		return []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser",
			"microsoft-edge", "microsoft-edge-stable", "brave-browser"}
	case "darwin":
		return []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}
	case "windows":
		var out []string
		for _, env := range []string{"ProgramFiles(x86)", "ProgramFiles", "LOCALAPPDATA"} {
			if dir := os.Getenv(env); dir != "" {
				out = append(out,
					filepath.Join(dir, "Microsoft", "Edge", "Application", "msedge.exe"),
					filepath.Join(dir, "Google", "Chrome", "Application", "chrome.exe"))
			}
		}
		return out
	}
	return nil
}

func lookBrowser(b string) (string, error) {
	if filepath.IsAbs(b) {
		if st, err := os.Stat(b); err != nil || st.IsDir() {
			return "", errors.New("not found")
		}
		return b, nil
	}
	return exec.LookPath(b)
}

// OpenDefault opens link with the desktop's default handler (tests replace it).
var OpenDefault = func(link string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = executil.CommandNoConsole("open", link)
	case "windows":
		cmd = executil.CommandNoConsole("rundll32", "url.dll,FileProtocolHandler", link)
	default:
		cmd = executil.CommandNoConsole("xdg-open", link)
	}
	return startDetached(cmd)
}

// startDetached starts cmd and reaps it in the background.
func startDetached(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
