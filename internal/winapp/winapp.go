// Package winapp is the platform-independent part of Syre's Windows desktop app
// (`syre app`, SYR-MAZXQ): whether the WebView2 runtime is installed, the names the
// single-instance mutex and window class take, the window's saved size and position,
// and what the app does with each message from the page. cmd/syre/app_windows.go is
// the WebView2 host that uses it; docs/design/desktop-app.md is the contract.
package winapp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/desktop"
)

// --- The WebView2 runtime ---

// Hive is a registry root.
type Hive int

const (
	LocalMachine Hive = iota
	CurrentUser
)

// RegString reads a string value (ok false: no such key or value).
type RegString func(hive Hive, key, name string) (value string, ok bool)

// runtimeClient is the Evergreen WebView2 Runtime's EdgeUpdate client.
const runtimeClient = `Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}`

// RuntimeVersion is the installed WebView2 Runtime's version ("" when none): the
// EdgeUpdate client's "pv", per machine (32- or 64-bit view) or per user. Microsoft's
// documented check: the runtime is installed when pv is there, non-empty and not
// 0.0.0.0.
func RuntimeVersion(read RegString) string {
	for _, k := range []struct {
		hive Hive
		key  string
	}{
		{LocalMachine, `SOFTWARE\WOW6432Node\` + runtimeClient},
		{LocalMachine, `SOFTWARE\` + runtimeClient},
		{CurrentUser, `Software\` + runtimeClient},
	} {
		if v, ok := read(k.hive, k.key, "pv"); ok {
			if v = strings.TrimSpace(v); v != "" && v != "0.0.0.0" {
				return v
			}
		}
	}
	return ""
}

// --- One app per Syre home ---

// Instance names the single-instance objects for one Syre home.
type Instance struct {
	// Mutex is held while the app runs (session-local).
	Mutex string
	// Class is the main window's class: a second launch finds the window by it.
	Class string
}

// InstanceFor names home's objects. Windows paths are case-insensitive, so
// C:\Users\A\.syre and c:\users\a\.syre\ are the same app.
// MsgQuit (WM_APP+4), posted to the app's window, quits the app: the tray's Quit Syre
// sends it after stopping the hub (SYR-VSAQ6).
const MsgQuit = 0x8000 + 4

func InstanceFor(home string) Instance {
	clean := strings.ToLower(strings.TrimRight(path.Clean(strings.ReplaceAll(home, `\`, "/")), "/"))
	sum := sha256.Sum256([]byte(clean))
	id := hex.EncodeToString(sum[:8])
	return Instance{Mutex: `Local\Syre.App.` + id, Class: "Syre.App." + id}
}

// --- The window's size and position ---

// WindowState is the window's last normal (restored) bounds, in screen pixels.
type WindowState struct {
	X         int  `json:"x"`
	Y         int  `json:"y"`
	Width     int  `json:"width"`
	Height    int  `json:"height"`
	Maximized bool `json:"maximized,omitempty"`
}

// Smallest window the app restores; anything smaller (or a corrupt file) gets the
// default size.
const (
	MinWidth  = 480
	MinHeight = 360
)

// DefaultWindow is the first window's restored size and initial state (placed by Windows, maximized).
var DefaultWindow = WindowState{Width: 1280, Height: 860, Maximized: true}

// Valid reports whether s is worth restoring.
func (s WindowState) Valid() bool {
	return s.Width >= MinWidth && s.Height >= MinHeight && s.Width <= 32768 && s.Height <= 32768 &&
		s.X > -32768 && s.X < 32768 && s.Y > -32768 && s.Y < 32768
}

// LoadWindowState reads path; ok false: no usable state (use DefaultWindow).
func LoadWindowState(path string) (WindowState, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return WindowState{}, false
	}
	var s WindowState
	if json.Unmarshal(b, &s) != nil || !s.Valid() {
		return WindowState{}, false
	}
	return s, true
}

// SaveWindowState writes s to path (atomically: a crash never leaves half a file).
func SaveWindowState(path string, s WindowState) error {
	if !s.Valid() {
		return fmt.Errorf("window state %+v is not worth keeping", s)
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// --- Messages from the page ---

// Host is what the page's messages can make the app do.
type Host interface {
	// Notify shows a toast.
	Notify(m desktop.Message) error
	// Eval runs script in the page's main frame.
	Eval(script string)
	// OpenExternal opens url with the default handler.
	OpenExternal(url string) error
}

// WindowHost is an optional interface a Host implements when the page draws the
// window's title bar (custom caption controls, drag, and Win11 Snap Layouts).
type WindowHost interface {
	WindowDrag()
	WindowDoubleClick()
	WindowMinimize()
	WindowMaximize()
	WindowClose()
	SetMaxButtonRect(x, y, w, h float64)
}

// ReloadHost is an optional interface a Host implements when it can clear cached assets
// and reload the page from the hub origin.
type ReloadHost interface {
	HardReload()
}

// ErrNotHub: a message from a page that is not the hub's (a subframe from elsewhere,
// or the window before it signed in).
var ErrNotHub = errors.New("message not from the hub's origin")

// HandleMessage checks one WebView2 web message (raw, sent by the document at source)
// and does what it asks. The window shows origin; only that origin's pages may talk to
// the app.
func HandleMessage(origin, source, raw string, h Host) error {
	if origin == "" || desktop.OriginOf(source) == "" || desktop.Decide(origin, source) != desktop.Stay {
		return ErrNotHub
	}
	m, err := desktop.ParseMessage(raw)
	if err != nil {
		return err
	}
	switch m.Type {
	case desktop.MsgNotify:
		return h.Notify(m)
	case desktop.MsgPermission, desktop.MsgRequestPermission:
		// Windows asks nothing of an app before its toasts (the user turns them off in
		// Settings, which the app cannot read): always granted.
		h.Eval(PermissionEvent(m.ID))
	case desktop.MsgOpenExternal:
		return h.OpenExternal(m.URL)
	case desktop.MsgWindowDrag:
		if wh, ok := h.(WindowHost); ok {
			wh.WindowDrag()
		}
	case desktop.MsgWindowDoubleClick:
		if wh, ok := h.(WindowHost); ok {
			wh.WindowDoubleClick()
		}
	case desktop.MsgWindowMinimize:
		if wh, ok := h.(WindowHost); ok {
			wh.WindowMinimize()
		}
	case desktop.MsgWindowMaximize:
		if wh, ok := h.(WindowHost); ok {
			wh.WindowMaximize()
		}
	case desktop.MsgWindowClose:
		if wh, ok := h.(WindowHost); ok {
			wh.WindowClose()
		}
	case desktop.MsgMaxButtonRect:
		if wh, ok := h.(WindowHost); ok {
			wh.SetMaxButtonRect(m.X, m.Y, m.Width, m.Height)
		}
	case desktop.MsgHardReload:
		if rh, ok := h.(ReloadHost); ok {
			rh.HardReload()
		}
	}
	return nil
}

// WindowStateEvent tells the page whether the Windows window is maximized.
func WindowStateEvent(maximized bool) string {
	return desktop.EventScript(map[string]any{
		"type":       desktop.EvWindow,
		"insetLeft":  0,
		"fullScreen": false,
		"maximized":  maximized,
	})
}

// PermissionEvent answers permission and requestPermission.
func PermissionEvent(id int) string {
	return desktop.EventScript(map[string]any{"type": desktop.EvPermission, "id": id, "state": "granted"})
}

// OpenEvent is the script for a toast click whose arguments are args (the notify's url):
// false when args is not a path in the app.
func OpenEvent(args string) (string, bool) {
	if !desktop.IsAppPath(args) {
		return "", false
	}
	return desktop.EventScript(map[string]any{"type": desktop.EvOpen, "url": args}), true
}

// --- Toasts ---

// Toast is a notify message ready for the toast XML: the toast template puts the
// launch arguments in an XML attribute and the text in CDATA, unescaped.
type Toast struct {
	Title, Body, Launch string
}

// ToastFor escapes m for the toast template.
func ToastFor(m desktop.Message) Toast {
	cdata := func(s string) string { return strings.ReplaceAll(s, "]]>", "]]]]><![CDATA[>") }
	return Toast{Title: cdata(m.Title), Body: cdata(m.Body), Launch: xmlAttr(m.URL)}
}

func xmlAttr(s string) string {
	return strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;", "'", "&apos;").Replace(s)
}

// --- COM activation ---

// EmbeddingArgs takes the "-Embedding" off a command line COM started (a toast was
// clicked while the app was not running: Windows runs the activator's LocalServer32
// with -Embedding appended), so syre runs `syre app` as usual. ok reports that it did.
func EmbeddingArgs(args []string) (out []string, ok bool) {
	if len(args) == 0 || !strings.EqualFold(args[len(args)-1], "-Embedding") {
		return args, false
	}
	out = args[:len(args)-1]
	if len(out) == 0 {
		out = []string{"app"}
	}
	return out, true
}
