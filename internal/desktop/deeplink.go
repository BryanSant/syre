package desktop

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Deep links (SYR-4X3J3): `syre open --path <path>` (the tray's Settings, Check for
// Updates…, a machine row) opens Syre on one of a few in-app paths. Only these are
// honoured, so a link cannot send the app anywhere surprising; the web app keeps the same
// list (web/src/app/core/routing/deep-link.ts).
var fleetPathRE = regexp.MustCompile(`^/fleet/[A-Za-z0-9-]{1,40}$`)

// DeepLink returns path when it is an allowed deep link, else "".
func DeepLink(path string) string {
	switch {
	case path == "/updates", path == "/settings":
		return path
	case fleetPathRE.MatchString(path):
		return path
	}
	return ""
}

// WithNext adds a deep link to a sign-in link as ?next=<path> (the web app opens it
// once signed in); link is returned unchanged when path is not an allowed deep link.
func WithNext(link, path string) string {
	if DeepLink(path) == "" {
		return link
	}
	u, err := url.Parse(link)
	if err != nil {
		return link
	}
	q := u.Query()
	q.Set("next", path)
	u.RawQuery = q.Encode()
	return u.String()
}

// openPathMaxAge bounds how old a pending deep link may be when an app takes it.
const openPathMaxAge = 2 * time.Minute

func openPathFile(home string) string { return filepath.Join(home, "app", "open-path") }

// WriteOpenPath leaves a deep link for the desktop app of home: the running app takes it
// when asked to show its window, a starting one when it signs in.
func WriteOpenPath(home, path string) error {
	if DeepLink(path) == "" || home == "" {
		return nil
	}
	f := openPathFile(home)
	if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
		return err
	}
	return os.WriteFile(f, []byte(path+"\n"), 0o600)
}

// TakeOpenPath returns and removes the pending deep link of home ("" when there is none
// or it is stale).
func TakeOpenPath(home string) string {
	if home == "" {
		return ""
	}
	f := openPathFile(home)
	fi, err := os.Stat(f)
	if err != nil {
		return ""
	}
	raw, err := os.ReadFile(f)
	_ = os.Remove(f)
	if err != nil || time.Since(fi.ModTime()) > openPathMaxAge {
		return ""
	}
	return DeepLink(strings.TrimSpace(string(raw)))
}
