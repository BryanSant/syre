package desktop

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// The page talks to the app with one JSON message channel: on WebKit (macOS, Linux)
// window.webkit.messageHandlers.syre.postMessage(string), on WebView2
// window.chrome.webview.postMessage(string). The app answers, and tells the page of
// notification clicks, by dispatching a "syrehost" CustomEvent on window (EventScript).

// Message types, page to app.
const (
	MsgNotify            = "notify"            // {title, body, tag, url}: show a native notification
	MsgPermission        = "permission"        // {id}: answer with the notification permission
	MsgRequestPermission = "requestPermission" // {id}: ask the user, then answer
	MsgOpenExternal      = "openExternal"      // {url}: open in the default browser
	// The page draws the title bar (SYR-M0SX9): its empty space was pressed, or
	// double-clicked, with the left button.
	MsgWindowDrag        = "windowDrag"        // move the window with the mouse
	MsgWindowDoubleClick = "windowDoubleClick" // zoom or minimize, as the OS is set
	MsgWindowMinimize    = "windowMinimize"    // minimize the window
	MsgWindowMaximize    = "windowMaximize"    // toggle maximize / restore
	MsgWindowClose       = "windowClose"       // close (hide) the window
	MsgMaxButtonRect     = "maxButtonRect"     // {x, y, width, height}: maximize button bounds (CSS px) for Win11 Snap Layouts
	MsgTitleBarHeight    = "titleBarHeight"    // {height}: the page's title bar, CSS px
	MsgPaste             = "paste"             // paste clipboard into the focused element (macOS WKWebView)
	MsgHardReload        = "hardReload"        // purge cached assets and reload from the hub origin
)

// Event types, app to page.
const (
	EvPermission = "permission" // {id, state: granted|denied|default}
	EvOpen       = "open"       // {url}: a path in the app (a notification click)
	EvWindow     = "window"     // {insetLeft, insetRight, fullScreen}: where the window's buttons are
	EvFileDrop   = "fileDrop"   // {paths: string[]}: local filesystem paths dropped onto the desktop window (SYR-7Z8RR)
)

// Message is one message from the page.
type Message struct {
	Type  string `json:"type"`
	ID    int    `json:"id,omitempty"`
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	Tag   string `json:"tag,omitempty"`
	URL   string `json:"url,omitempty"`
	// Geometry in CSS pixels (titleBarHeight uses Height; maxButtonRect uses X, Y, Width, Height).
	X      float64 `json:"x,omitempty"`
	Y      float64 `json:"y,omitempty"`
	Width  float64 `json:"width,omitempty"`
	Height float64 `json:"height,omitempty"`
}

// Limits on what the page may send.
const (
	maxTitle = 200
	maxBody  = 1000
	maxTag   = 200
	maxURL   = 2048
)

// ParseMessage decodes and checks a message from the page. A notify's url must be a
// path in the app ("/command/t-1"), never another origin.
func ParseMessage(raw string) (Message, error) {
	var m Message
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return Message{}, fmt.Errorf("bad message: %w", err)
	}
	switch m.Type {
	case MsgNotify:
		if m.Title == "" {
			return Message{}, errors.New("notify needs a title")
		}
		m.Title, m.Body, m.Tag = clip(m.Title, maxTitle), clip(m.Body, maxBody), clip(m.Tag, maxTag)
		if m.URL != "" && !IsAppPath(m.URL) {
			return Message{}, fmt.Errorf("notify url %q is not a path in the app", m.URL)
		}
	case MsgPermission, MsgRequestPermission, MsgWindowDrag, MsgWindowDoubleClick,
		MsgWindowMinimize, MsgWindowMaximize, MsgWindowClose, MsgPaste, MsgHardReload:
	case MsgMaxButtonRect:
		if m.X < 0 || m.Y < 0 || m.Width < 0 || m.Height < 0 || m.Width > 400 || m.Height > 200 {
			return Message{}, fmt.Errorf("maxButtonRect (%v,%v,%v,%v) is out of range", m.X, m.Y, m.Width, m.Height)
		}
	case MsgTitleBarHeight:
		if m.Height < 20 || m.Height > 120 {
			return Message{}, fmt.Errorf("title bar height %v is out of range", m.Height)
		}
	case MsgOpenExternal:
		if len(m.URL) > maxURL || Decide("", m.URL) != External {
			return Message{}, fmt.Errorf("cannot open %q outside the app", m.URL)
		}
	default:
		return Message{}, fmt.Errorf("unknown message %q", m.Type)
	}
	return m, nil
}

// IsAppPath reports whether p is a path on the app's own origin: "/x", not "//host".
func IsAppPath(p string) bool {
	return len(p) <= maxURL && strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "//") &&
		!strings.ContainsAny(p, "\\\r\n")
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}

// InjectScript is what the app runs in the main frame before any page script:
// window.__syreHost tells the web app it is in the desktop app (its HostService).
// platform is "macos", "windows" or "linux"; bridge is "webkit" or "webview2".
func InjectScript(platform, bridge, version string) string {
	return InjectScriptWithTitleBar(platform, bridge, version, nil)
}

// InjectScriptWithTitleBar is like InjectScript, with an optional titleBar descriptor
// (e.g. {"style": "overlay", "insetLeft": 0, "controls": "windows"}).
func InjectScriptWithTitleBar(platform, bridge, version string, titleBar map[string]any) string {
	m := map[string]any{"platform": platform, "bridge": bridge, "version": version}
	if titleBar != nil {
		m["titleBar"] = titleBar
	}
	info, _ := json.Marshal(m)
	return "if (window.top === window) { Object.defineProperty(window, '__syreHost', " +
		"{ value: Object.freeze(" + string(info) + "), configurable: false, writable: false }); " +
		"window.addEventListener('keydown', function(e) { " +
		"if ((e.ctrlKey || e.metaKey) && !e.shiftKey && !e.altKey && e.key && e.key.toLowerCase() === 'p') { e.preventDefault(); } " +
		"}, true); }"
}

// EventScript dispatches one "syrehost" event to the page (detail is JSON-encoded).
func EventScript(detail any) string {
	b, err := json.Marshal(detail)
	if err != nil {
		return ""
	}
	return "window.dispatchEvent(new CustomEvent('syrehost', { detail: " + string(b) + " }));"
}

const (
	maxDroppedPaths = 32
	maxDroppedPath  = 4096
)

// FileDropEvent builds the "syrehost" fileDrop event script for local OS paths dropped
// onto the desktop window (SYR-7Z8RR). Returns "" when no valid paths remain.
func FileDropEvent(paths []string) string {
	clean := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || len(p) > maxDroppedPath || strings.ContainsAny(p, "\r\n\x00") {
			continue
		}
		clean = append(clean, p)
		if len(clean) >= maxDroppedPaths {
			break
		}
	}
	if len(clean) == 0 {
		return ""
	}
	return EventScript(map[string]any{"type": EvFileDrop, "paths": clean})
}
