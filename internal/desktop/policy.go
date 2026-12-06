package desktop

import (
	"net/url"
	"strings"
)

// Action is what the app does with a navigation of its window.
type Action int

const (
	// Stay: load it in the window (the hub's own origin, about:blank).
	Stay Action = iota
	// External: cancel it and open the URL in the default browser (or mail app).
	External
	// Launcher: a syre:// link (the signed-out page's "Sign in on this Mac"): cancel it
	// and sign the window in again with a fresh `syre open --json` link.
	Launcher
	// Ignore: cancel it and do nothing (javascript:, file:, data: and other schemes).
	Ignore
)

func (a Action) String() string {
	switch a {
	case Stay:
		return "stay"
	case External:
		return "external"
	case Launcher:
		return "launcher"
	case Ignore:
	}
	return "ignore"
}

// externalSchemes open outside the app; any other scheme is ignored.
var externalSchemes = map[string]bool{"http": true, "https": true, "mailto": true}

// Decide says what to do with a main-frame navigation to raw while the window shows
// origin (Link.Origin). New-window requests (target=_blank, window.open) go through
// it too; a Stay for one loads in the same window.
func Decide(origin, raw string) Action {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return Ignore
	}
	scheme := strings.ToLower(u.Scheme)
	switch {
	case scheme == "about" && (u.Opaque == "blank" || u.Opaque == "srcdoc"):
		return Stay
	case scheme == "syre":
		return Launcher
	case (scheme == "http" || scheme == "https") && origin != "" && sameOrigin(origin, u):
		return Stay
	case externalSchemes[scheme] && (scheme == "mailto" || u.Host != ""):
		return External
	}
	return Ignore
}

// sameOrigin compares u with origin, treating a default port as written or not.
func sameOrigin(origin string, u *url.URL) bool {
	o, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return strings.EqualFold(o.Scheme, u.Scheme) && strings.EqualFold(o.Hostname(), u.Hostname()) &&
		port(o) == port(u)
}

func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}
