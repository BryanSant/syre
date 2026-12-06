package host

import (
	"github.com/BryanSant/syre/internal/desktop"
)

// Page is the window's web view, as the bridge sees it. Its methods run on the GTK
// thread.
type Page interface {
	// MainURI is the URI the main frame shows now.
	MainURI() string
	// Eval runs script in the main frame.
	Eval(script string)
	// Present brings the window forward.
	Present()
}

// Notifier shows a native notification for a notify message.
type Notifier interface {
	Notify(m desktop.Message) error
}

// Bridge handles the page's messages (window.webkit.messageHandlers.syre) and tells the
// page of notification clicks. Use it on the GTK thread only.
type Bridge struct {
	// Origin is the hub's origin (desktop.Link.Origin): the only one whose pages may
	// send messages. Empty before the window is signed in.
	Origin            string
	Page              Page
	Notifier          Notifier
	OpenExternal      func(string) error
	WindowDrag        func()
	WindowDoubleClick func()
	TitleBarHeight    func(float64)
	HardReload        func()
	Logf              func(format string, args ...any)
}

// Permission is what the Linux app answers permission and requestPermission with:
// notifications are always allowed (the desktop, not the app, mutes them).
const Permission = "granted"

// Receive handles one message from the page. A message from a page not on the hub's
// origin, or one desktop.ParseMessage rejects, is dropped, except windowDrag and
// windowDoubleClick which are accepted from the main frame regardless of origin (so
// the status page can drag the window).
func (b *Bridge) Receive(raw string) {
	m, err := desktop.ParseMessage(raw)
	if err != nil {
		b.logf("dropped a message: %v", err)
		return
	}
	switch m.Type {
	case desktop.MsgWindowDrag:
		if b.WindowDrag != nil {
			b.WindowDrag()
		}
		return
	case desktop.MsgWindowDoubleClick:
		if b.WindowDoubleClick != nil {
			b.WindowDoubleClick()
		}
		return
	}
	if b.Origin == "" || desktop.OriginOf(b.Page.MainURI()) != b.Origin {
		b.logf("dropped a message from %q (not %s)", b.Page.MainURI(), b.Origin)
		return
	}
	switch m.Type {
	case desktop.MsgNotify:
		if b.Notifier == nil {
			return
		}
		if err := b.Notifier.Notify(m); err != nil {
			b.logf("notification: %v", err)
		}
	case desktop.MsgPermission, desktop.MsgRequestPermission:
		b.Page.Eval(desktop.EventScript(map[string]any{"type": desktop.EvPermission, "id": m.ID, "state": Permission}))
	case desktop.MsgOpenExternal:
		if b.OpenExternal != nil {
			if err := b.OpenExternal(m.URL); err != nil {
				b.logf("open %s: %v", m.URL, err)
			}
		}
	case desktop.MsgTitleBarHeight:
		if b.TitleBarHeight != nil {
			b.TitleBarHeight(m.Height)
		}
	case desktop.MsgHardReload:
		if b.HardReload != nil {
			b.HardReload()
		}
	}
}

// NotificationClicked brings the window forward and tells the page to show path (a
// notify message's url, a path in the app).
func (b *Bridge) NotificationClicked(path string) {
	b.Page.Present()
	if path == "" || !desktop.IsAppPath(path) {
		return
	}
	b.Page.Eval(desktop.EventScript(map[string]any{"type": desktop.EvOpen, "url": path}))
}

func (b *Bridge) logf(format string, args ...any) {
	if b.Logf != nil {
		b.Logf(format, args...)
	}
}

// Request is the kind of navigation WebKitGTK asks about in decide-policy.
type Request int

const (
	// Navigation is a navigation of the main frame.
	Navigation Request = iota
	// NewWindow is a new-window request (target=_blank, window.open).
	NewWindow
)

// Step is what the window does with a navigation, from desktop.Decide.
type Step struct {
	Use      bool   // let WebKit go ahead; otherwise ignore the request, then:
	Load     string // load this URI in the window
	External string // open this URI with the desktop's default handler
	SignIn   bool   // sign in again (syre open --json) and load the new link
}

// Navigate decides a navigation to uri while the window is signed in to origin.
func Navigate(origin string, req Request, uri string) Step {
	switch desktop.Decide(origin, uri) {
	case desktop.Stay:
		if req == NewWindow {
			return Step{Load: uri}
		}
		return Step{Use: true}
	case desktop.External:
		return Step{External: uri}
	case desktop.Launcher:
		return Step{SignIn: true}
	case desktop.Ignore:
	}
	return Step{}
}

// NavOther is WEBKIT_NAVIGATION_TYPE_OTHER: not a link click, form or history step.
const NavOther = 5

// NavigateAction decides a decide-policy navigation action. WebKitGTK does not say
// which frame a navigation action is for, and subframes are not policed. So when the
// main frame's responses are checked (responses: WebKitGTK 2.40 and later), one that
// may be a subframe's (navigation type "other" without a user gesture: an iframe's
// src, or a script's location change) goes ahead, except to syre://, and
// MainFrameResponse stops it if it was the main frame's. Link clicks, form submissions
// and history steps are policed in every frame.
func NavigateAction(origin string, req Request, uri string, navType int, userGesture, responses bool) Step {
	step := Navigate(origin, req, uri)
	if responses && req == Navigation && navType == NavOther && !userGesture && !step.SignIn {
		return Step{Use: true}
	}
	return step
}

// MainFrameResponse decides the response to a main-frame load of uri (after any
// redirects): one that would not stay is ignored (Use false), so the page does not
// change, then handled as Navigate says. A load without a URI goes ahead.
func MainFrameResponse(origin, uri string) Step {
	if uri == "" {
		return Step{Use: true}
	}
	return Navigate(origin, Navigation, uri)
}
