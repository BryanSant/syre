package winapp

import (
	"path"
	"strings"
)

// Proc is one process of a process table, as WebViewHosts reads it.
type Proc struct {
	PID, Parent int
	// Name is its image's file name (msedgewebview2.exe, syre.exe).
	Name string
	// Argv is its command line ("" entries when it could not be read).
	Argv []string
}

// WebViewHosts are the app processes (`syre app`) of home found through their WebView2
// browsers, window or not: a browser process (msedgewebview2.exe with
// --embedded-browser-webview and no --type) whose --user-data-dir is in home, started by
// a syre.exe. The app's window is how it is usually found (InstanceFor's class); an app
// whose window is gone still runs WebView2 (and starts it again when it ends), and holds
// files in home and its single-instance mutex, so it is found this way too.
func WebViewHosts(procs []Proc, home string) []int {
	byPID := make(map[int]Proc, len(procs))
	for _, p := range procs {
		byPID[p.PID] = p
	}
	root := cleanWinPath(home)
	seen := map[int]bool{}
	var out []int
	for _, p := range procs {
		if !strings.EqualFold(p.Name, "msedgewebview2.exe") {
			continue
		}
		embedded, child, dir := false, false, ""
		for _, a := range p.Argv {
			switch {
			case strings.HasPrefix(a, "--type="):
				child = true // a renderer, GPU or utility process: its browser's child
			case strings.HasPrefix(a, "--embedded-browser-webview"):
				embedded = true
			case strings.HasPrefix(a, "--user-data-dir="):
				dir = strings.Trim(strings.TrimPrefix(a, "--user-data-dir="), `"`)
			}
		}
		if !embedded || child || dir == "" || !withinWinPath(root, cleanWinPath(dir)) {
			continue
		}
		host, ok := byPID[p.Parent]
		if !ok || !strings.EqualFold(host.Name, "syre.exe") || seen[host.PID] {
			continue
		}
		seen[host.PID] = true
		out = append(out, host.PID)
	}
	return out
}

// cleanWinPath is a Windows path in one spelling: forward slashes, lower case, clean.
func cleanWinPath(p string) string {
	return strings.ToLower(strings.TrimRight(path.Clean(strings.ReplaceAll(p, `\`, "/")), "/"))
}

// withinWinPath reports whether p is root or inside it (both cleanWinPath).
func withinWinPath(root, p string) bool {
	return root != "" && root != "." && (p == root || strings.HasPrefix(p, root+"/"))
}
