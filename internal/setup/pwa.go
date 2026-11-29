package setup

import (
	"context"
	"encoding/xml"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// A browser's installed-app shim for this hub (SYR-RAA5X): Chrome or Edge "Install
// Syre" makes one, and Spotlight or the applications menu may offer it before the
// launcher. The shim opens the hub's start page with no credential, so a new hub or an
// expired session lands on the pairing screen; the launcher signs in by itself. Setup
// says so and leaves the shim alone: it is the user's.

// pwaNames are the names Syre's web manifest has had.
var pwaNames = []string{"Syre", "Syre — Distributed Agent Control Plane"}

// PWAShims are the browser app shims that open this hub (port is its port).
func (s *Setup) PWAShims(port int) []string {
	switch s.Layout.GOOS {
	case "darwin":
		return macPWAShims(s.Layout.Home, port)
	case "linux":
		return linuxPWAShims(s.applicationsDir(), port)
	}
	return nil
}

// macPWAShims finds ~/Applications/<Browser> Apps.localized/*.app (Chrome, Edge, Brave
// and other Chromium browsers) whose CrAppModeShortcutURL is this hub.
func macPWAShims(home string, port int) []string {
	apps, _ := filepath.Glob(filepath.Join(home, "Applications", "* Apps.localized", "*.app"))
	var out []string
	for _, app := range apps {
		f, err := os.Open(filepath.Join(app, "Contents", "Info.plist"))
		if err != nil {
			continue
		}
		u := plistString(f, "CrAppModeShortcutURL")
		f.Close()
		if isHubURL(u, port) {
			out = append(out, app)
		}
	}
	return out
}

// plistString reads a string value from an XML property list ("" when absent).
func plistString(r io.Reader, key string) string {
	d := xml.NewDecoder(r)
	next := false
	for {
		tok, err := d.Token()
		if err != nil {
			return ""
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		var text string
		switch se.Name.Local {
		case "key":
			if d.DecodeElement(&text, &se) == nil {
				next = text == key
			}
			continue
		case "string":
			if d.DecodeElement(&text, &se) == nil && next {
				return text
			}
		}
		next = false
	}
}

// linuxPWAShims finds the user's chrome-*.desktop, msedge-*.desktop (and other
// Chromium browsers') entries for this hub: an --app=<hub URL> shortcut, or an
// installed app (--app-id, no URL in the file) named like Syre's manifest.
func linuxPWAShims(dir string, port int) []string {
	var out []string
	for _, prefix := range []string{"chrome-", "msedge-", "chromium-", "brave-"} {
		files, _ := filepath.Glob(filepath.Join(dir, prefix+"*.desktop"))
		for _, file := range files {
			b, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			if linuxShimIsHub(string(b), port) {
				out = append(out, file)
			}
		}
	}
	return out
}

func linuxShimIsHub(entry string, port int) bool {
	var name, exec string
	for _, line := range strings.Split(entry, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "Name":
			if name == "" {
				name = v
			}
		case "Exec":
			if exec == "" {
				exec = v
			}
		}
	}
	for _, f := range strings.Fields(exec) {
		if u, ok := strings.CutPrefix(f, "--app="); ok && isHubURL(strings.Trim(u, `"'`), port) {
			return true
		}
	}
	if !strings.Contains(exec, "--app-id=") {
		return false
	}
	for _, n := range pwaNames {
		if name == n {
			return true
		}
	}
	return false
}

// isHubURL reports whether u is this machine's hub on port.
func isHubURL(u string, port int) bool {
	p, err := url.Parse(u)
	if err != nil || (p.Scheme != "http" && p.Scheme != "https") {
		return false
	}
	if p.Port() != strconv.Itoa(port) {
		return false
	}
	host := strings.ToLower(p.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	if host == "localhost" {
		return true
	}
	if h, err := os.Hostname(); err == nil {
		h = strings.ToLower(h)
		short, _, _ := strings.Cut(h, ".")
		return host == h || host == short || host == short+".local"
	}
	return false
}

// launcherName is what setup calls the launcher.
func (s *Setup) launcherName() string {
	switch s.Layout.GOOS {
	case "darwin":
		return "Syre.app"
	case "linux":
		return "Syre in your applications (syre.desktop)"
	}
	return "the Syre launcher"
}

// pwaLines reports each browser shim for this hub (setup and --status). With
// --remove-pwa, setup removes the shim's file (SYR-MAZXQ). The browser keeps the app in
// its profile and makes the shim again unless the app is also removed there, so setup
// says where.
func (s *Setup) pwaLines(ctx context.Context, status bool) {
	if !s.enabled(PartLauncher) {
		return
	}
	p, err := s.hubPort(ctx)
	if err != nil {
		return
	}
	removed := false
	for _, shim := range s.PWAShims(p.Port) {
		apps := browserAppsPage(shim)
		if !status && s.Opts.RemovePWA {
			if s.Opts.DryRun {
				s.printf("  %-8s %-9s %-8s %s (and remove Syre in %s)\n", "remove", PartLauncher, "pwa", shim, apps)
				continue
			}
			if err := os.RemoveAll(shim); err != nil {
				s.printf("  %-8s %-9s %-8s %s (could not remove: %v)\n", "found", PartLauncher, "pwa", shim, err)
				continue
			}
			removed = true
			s.printf("  %-8s %-9s %-8s %s (also remove Syre in %s, or the browser makes it again)\n", "removed", PartLauncher, "pwa", shim, apps)
			continue
		}
		detail := "a browser's app for this hub; " + s.launcherName() + " replaces it: `syre setup --remove-pwa` removes it, and Syre in " + apps
		if status {
			s.printf("%-9s %-8s %-8s %s (%s)\n", PartLauncher, "found", "pwa", shim, detail)
		} else {
			s.printf("  %-8s %-9s %-8s %s (%s)\n", "found", PartLauncher, "pwa", shim, detail)
		}
	}
	if removed {
		s.afterLauncherRemoved(ctx)
	}
}

// browserAppsPage is where the user removes the shim's app in its browser.
func browserAppsPage(shim string) string {
	name := strings.ToLower(filepath.Base(filepath.Dir(shim)) + " " + filepath.Base(shim))
	switch {
	case strings.Contains(name, "edge"):
		return "edge://apps"
	case strings.Contains(name, "brave"):
		return "brave://apps"
	}
	return "chrome://apps"
}
