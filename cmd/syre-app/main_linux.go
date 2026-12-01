//go:build linux

// Command syre-app is Syre's desktop app on Linux (SYR-MAZXQ): the hub's web UI in a
// WebKitGTK window, signed in by `syre open --json`. syre embeds it and `syre app`
// runs it with --syre <path of syre>. It loads WebKitGTK (webkitgtk-6.0 with GTK 4,
// else webkit2gtk-4.1 or 4.0 with GTK 3) at run time through purego, so it builds
// without cgo; that makes it dynamically linked, which is why it is not part of syre.
// Without WebKitGTK or a display it runs `syre open --fallback`.
// docs/design/desktop-app.md has the contract.
package main

import (
	"context"
	"flag"
	"fmt"
	"html"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"github.com/BryanSant/syre/cmd/syre-app/internal/host"
	"github.com/BryanSant/syre/internal/desktop"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/ebitengine/purego"
)

// version is set at build time (-X main.version=...).
var version = "dev"

// GTK runs on the process's main thread, the one main starts on.
func init() { runtime.LockOSThread() }

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "syre-app: "+format+"\n", args...)
}

func main() { os.Exit(run()) }

func run() int {
	syre := flag.String("syre", "", "the syre binary, which signs the window in (syre open --json)")
	flag.Parse()
	if *syre == "" {
		p, err := exec.LookPath("syre")
		if err != nil {
			logf("no --syre and no syre on PATH")
			return 2
		}
		*syre = p
	}
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return fallback(*syre, "no display")
	}

	// One app per Syre home: a second one brings the first window forward.
	var ln net.Listener
	if home, err := syrehome.Home(); err == nil {
		l, running, err := host.Claim(host.SocketPath(os.Getenv, home, os.Getuid()))
		switch {
		case running:
			return 0
		case err != nil:
			logf("single-instance socket: %v", err)
		default:
			ln = l
			defer ln.Close()
		}
	}

	lib, err := loadWebKit()
	if err != nil {
		return fallback(*syre, "no WebKitGTK: "+err.Error())
	}
	a := &app{syre: *syre}
	if err := a.start(lib); err != nil {
		return fallback(*syre, err.Error())
	}
	if ln != nil {
		home, _ := syrehome.Home()
		go host.Serve(ln, func() {
			logf("another launch: showing the window")
			a.onMain(func() {
				// `syre open --path` (the tray) left a deep link for the running app.
				if path := desktop.TakeOpenPath(home); path != "" {
					a.bridge.NotificationClicked(path)
					return
				}
				a.present("")
			})
		})
	}
	gMainLoopRun(a.loop)
	return 0
}

// fallback runs `syre open --fallback`: a browser's app window, else the default
// browser.
func fallback(syre, why string) int {
	logf("%s; opening Syre in a browser", why)
	cmd := exec.Command(syre, "open", "--fallback")
	cmd.Env = append(os.Environ(), desktop.EnvApp+"=1")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		logf("syre open --fallback: %v", err)
		return 1
	}
	return 0
}

// app is the window. Its fields belong to the GTK thread.
type app struct {
	syre   string
	lib    webkitLib
	loop   uintptr
	win    uintptr
	view   uintptr
	bridge *host.Bridge

	statePath string
	signedIn  bool // the window got a sign-in link
	signingIn bool

	mu    sync.Mutex
	queue []func()
}

// the app, for the C callbacks.
var theApp *app

// C callbacks (purego.NewCallback): made once, kept for the process's life.
var (
	cbIdle          = purego.NewCallback(func(uintptr) uintptr { theApp.runQueue(); return 0 })
	cbDecidePolicy  = purego.NewCallback(func(_, decision, kind, _ uintptr) uintptr { return theApp.decidePolicy(decision, int(kind)) })
	cbCreate        = purego.NewCallback(func(_, action, _ uintptr) uintptr { theApp.create(action); return 0 })
	cbScriptMessage = purego.NewCallback(func(_, value, _ uintptr) uintptr { theApp.scriptMessage(value); return 0 })
	cbCloseRequest4 = purego.NewCallback(func(_, _ uintptr) uintptr { theApp.quit(); return 0 })
	cbDeleteEvent3  = purego.NewCallback(func(_, _, _ uintptr) uintptr { theApp.quit(); return 0 })
	cbKeyPressed4   = purego.NewCallback(func(_, keyval, _, state, _ uintptr) uintptr {
		return gbool(theApp.key(uint32(keyval), uint32(state)))
	})
	cbKeyPress3 = purego.NewCallback(func(_, event, _ uintptr) uintptr {
		var keyval, state uint32
		gdkEventGetKeyval(event, &keyval)
		gdkEventGetState(event, &state)
		return gbool(theApp.key(keyval, state))
	})
	// After the page: keys it did not handle.
	cbKeyUnhandled4 = purego.NewCallback(func(_, keyval, _, state, _ uintptr) uintptr {
		return gbool(theApp.unhandledKey(uint32(keyval), uint32(state)))
	})
	cbKeyUnhandled3 = purego.NewCallback(func(_, event, _ uintptr) uintptr {
		var keyval, state uint32
		gdkEventGetKeyval(event, &keyval)
		gdkEventGetState(event, &state)
		return gbool(theApp.unhandledKey(keyval, state))
	})
	cbProcessTerminated = purego.NewCallback(func(_, reason, _ uintptr) uintptr {
		logf("the web process ended (reason %d); reloading", reason)
		webkitWebViewReload(theApp.view)
		return 0
	})
	// Suppress WebKitGTK's built-in context menu (Syre renders its own). Returning
	// TRUE (1) tells WebKitGTK the menu was handled; works for both 6.0 (4 args) and
	// 4.x (5 args) since unused register args are ignored.
	cbContextMenu = purego.NewCallback(func(_, _, _, _, _ uintptr) uintptr { return 1 })
)

func gbool(b bool) uintptr {
	if b {
		return 1
	}
	return 0
}

// start makes the window and begins signing it in.
func (a *app) start(lib webkitLib) error {
	theApp, a.lib = a, lib
	gSetPrgname("syre") // the Wayland app_id and X11 WM_CLASS: syre.desktop's StartupWMClass
	gSetApplicationName("Syre")
	// Only DISPLAY: X11. GDK would otherwise try Wayland's default socket, wayland-0,
	// and show the window on another session's desktop.
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("GDK_BACKEND") == "" {
		gdkSetAllowedBackends("x11")
	}
	if lib.gtk4 {
		if gtk4InitCheck() == 0 {
			return fmt.Errorf("GTK 4 could not open the display")
		}
	} else {
		gdkSetProgramClass("syre")
		if gtk3InitCheck(0, 0) == 0 {
			return fmt.Errorf("GTK 3 could not open the display")
		}
	}
	a.loop = gMainLoopNew(0, 0)

	home, _ := os.UserHomeDir()
	dirs := host.UserDirs(os.Getenv, home)
	for _, d := range []string{dirs.State, dirs.Data, dirs.Cache} {
		_ = os.MkdirAll(d, 0o700)
	}
	a.statePath = host.StateFile(dirs.State)
	st := host.LoadState(a.statePath)

	if lib.gtk4 {
		a.win = gtk4WindowNew()
	} else {
		a.win = gtk3WindowNew(0) // GTK_WINDOW_TOPLEVEL
	}
	gtkWindowSetTitle(a.win, "Syre")
	gtkWindowSetIconName(a.win, "syre")
	gtkWindowSetDefaultSize(a.win, int32(st.Width), int32(st.Height))
	if st.Placed && !lib.gtk4 {
		gtkWindowMove(a.win, int32(st.X), int32(st.Y))
	}
	if st.Maximized {
		gtkWindowMaximize(a.win)
	}

	ucm := webkitUserContentManagerNew()
	script := webkitUserScriptNew(desktop.InjectScript("linux", "webkit", version), injectTopFrame, injectAtDocumentStart, 0, 0)
	webkitUserContentManagerAddScript(ucm, script)
	webkitUserScriptUnref(script)
	connect(ucm, "script-message-received::syre", cbScriptMessage)
	if lib.gtk4 {
		webkitRegisterScriptMessageHandler6(ucm, "syre", 0)
	} else {
		webkitRegisterScriptMessageHandler4(ucm, "syre")
	}

	cookies := dirs.Data + "/cookies.sqlite"
	if lib.gtk4 {
		session := webkitNetworkSessionNew(dirs.Data, dirs.Cache)
		webkitCookieManagerSetPersistent(webkitNetworkSessionGetCookieManager(session), cookies, cookieStorageSQLite)
		a.view = gObjectNew2(webkitWebViewGetType(), "network-session", session, "user-content-manager", ucm, 0)
	} else {
		manager := webkitWebsiteDataManagerNew("base-data-directory", dirs.Data, "base-cache-directory", dirs.Cache, 0)
		ctx := webkitWebContextNewWithDataManager(manager)
		webkitCookieManagerSetPersistent(webkitWebContextGetCookieManager(ctx), cookies, cookieStorageSQLite)
		a.view = gObjectNew2(webkitWebViewGetType(), "web-context", ctx, "user-content-manager", ucm, 0)
	}
	if a.view == 0 {
		return fmt.Errorf("WebKitGTK %s could not make a web view", lib.api)
	}

	settings := webkitWebViewGetSettings(a.view)
	webkitSettingsSetUserAgentWithAppInfo(settings, "SyreDesktop", version)
	if version == "dev" || os.Getenv("SYRE_APP_INSPECTOR") != "" {
		webkitSettingsSetEnableDeveloperExtras(settings, 1)
	}
	if webkitSettingsSetBackForwardGestures != nil {
		webkitSettingsSetBackForwardGestures(settings, 0)
	}

	a.bridge = &host.Bridge{
		Page: page{a},
		Notifier: host.NewNotifications(func(url, token string) {
			a.onMain(func() {
				a.present(token)
				a.bridge.NotificationClicked(url)
			})
		}),
		OpenExternal: desktop.OpenDefault,
		Logf:         logf,
	}

	connect(a.view, "decide-policy", cbDecidePolicy)
	connect(a.view, "create", cbCreate)
	connect(a.view, "web-process-terminated", cbProcessTerminated)
	connect(a.view, "context-menu", cbContextMenu)
	if lib.gtk4 {
		ctrl := gtkEventControllerKeyNew()
		gtkEventControllerSetPropagationPhase(ctrl, gtkPhaseCapture)
		connect(ctrl, "key-pressed", cbKeyPressed4)
		gtkWidgetAddController(a.win, ctrl)
		after := gtkEventControllerKeyNew() // the bubble phase: after the web view
		connect(after, "key-pressed", cbKeyUnhandled4)
		gtkWidgetAddController(a.win, after)
		connect(a.win, "close-request", cbCloseRequest4)
		gtkWindowSetChild(a.win, a.view)
		gtkWindowPresent(a.win)
	} else {
		connect(a.win, "key-press-event", cbKeyPress3)
		gSignalConnectData(a.win, "key-press-event", cbKeyUnhandled3, 0, 0, gConnectAfter)
		connect(a.win, "delete-event", cbDeleteEvent3)
		gtkContainerAdd(a.win, a.view)
		gtkWidgetShowAll(a.win)
	}
	logf("WebKitGTK %s (%s), version %s", lib.api, lib.file, version)

	webkitWebViewLoadHTML(a.view, statusPage("Starting Syre…", ""), "about:blank")
	a.signIn()
	return nil
}

// onMain runs f on the GTK thread (from any goroutine).
func (a *app) onMain(f func()) {
	a.mu.Lock()
	first := len(a.queue) == 0
	a.queue = append(a.queue, f)
	a.mu.Unlock()
	if first {
		gIdleAdd(cbIdle, 0)
	}
}

func (a *app) runQueue() {
	a.mu.Lock()
	q := a.queue
	a.queue = nil
	a.mu.Unlock()
	for _, f := range q {
		f()
	}
}

// signIn loads a fresh `syre open --json` link (it starts the hub when needed).
func (a *app) signIn() {
	if a.signingIn {
		return
	}
	a.signingIn = true
	go func() {
		link, err := desktop.SignIn(context.Background(), a.syre)
		a.onMain(func() {
			a.signingIn = false
			if err != nil {
				logf("sign-in: %v", err)
				if !a.signedIn {
					webkitWebViewLoadHTML(a.view, statusPage("Syre could not start", err.Error()+"\n\nPress Ctrl+R to try again."), "about:blank")
				}
				return
			}
			a.bridge.Origin = link.Origin
			a.signedIn = true
			webkitWebViewLoadURI(a.view, link.URL)
		})
	}()
}

// decidePolicy is decide-policy: navigations and new-window requests go through
// desktop.Decide, and so does the main frame's response, for navigations that may have
// been a subframe's.
func (a *app) decidePolicy(decision uintptr, kind int) uintptr {
	var req host.Request
	switch kind {
	case policyNavigationAction:
		req = host.Navigation
	case policyNewWindowAction:
		req = host.NewWindow
	case policyResponse:
		return a.decideResponse(decision)
	default:
		return 0
	}
	action := webkitNavigationDecisionGetAction(decision)
	uri := goString(webkitURIRequestGetURI(webkitNavigationActionGetRequest(action)))
	step := host.NavigateAction(a.bridge.Origin, req, uri, int(webkitNavigationActionGetType(action)),
		webkitNavigationActionIsUserGesture(action) != 0, hasResponseCheck)
	if step.Use {
		webkitPolicyDecisionUse(decision)
		return 1
	}
	webkitPolicyDecisionIgnore(decision)
	a.follow(step, uri)
	return 1
}

// create is the web view's "create" (window.open, which WebKitGTK does not pass
// through decide-policy): it goes through desktop.Decide as a new-window request, and
// no window is made.
func (a *app) create(action uintptr) {
	if action == 0 {
		return
	}
	uri := goString(webkitURIRequestGetURI(webkitNavigationActionGetRequest(action)))
	if uri == "" {
		return
	}
	a.follow(host.Navigate(a.bridge.Origin, host.NewWindow, uri), uri)
}

// decideResponse stops a main-frame load that left the hub's origin (a script's
// location change, a server's redirect) before its page replaces the window's.
func (a *app) decideResponse(decision uintptr) uintptr {
	if !hasResponseCheck || webkitResponseDecisionIsMainFrameMain(decision) == 0 {
		return 0 // WebKit's default
	}
	uri := goString(webkitURIResponseGetURI(webkitResponseDecisionGetResponse(decision)))
	step := host.MainFrameResponse(a.bridge.Origin, uri)
	if step.Use {
		return 0
	}
	webkitPolicyDecisionIgnore(decision)
	a.follow(step, uri)
	return 1
}

// follow does what a navigation that was not let through calls for.
func (a *app) follow(step host.Step, uri string) {
	switch {
	case step.Load != "":
		a.onMain(func() { webkitWebViewLoadURI(a.view, step.Load) })
	case step.External != "":
		logf("opening %s outside the app", step.External)
		if err := desktop.OpenDefault(step.External); err != nil {
			logf("open %s: %v", step.External, err)
		}
	case step.SignIn:
		logf("signing in again (%s)", uri)
		a.signIn()
	default:
		logf("ignored a navigation to %q", truncate(uri, 200))
	}
}

// scriptMessage is script-message-received::syre: a JSCValue (6.0) or a
// WebKitJavascriptResult (4.x) holding one JSON string.
func (a *app) scriptMessage(value uintptr) {
	if !a.lib.gtk4 {
		value = webkitJavascriptResultGetJSValue(value)
	}
	p := jscValueToString(value)
	s := goString(p)
	gFree(p)
	logf("message %s", truncate(s, 200))
	a.bridge.Receive(s)
}

// key handles Ctrl+R and F5 (reload) and Ctrl+Q (quit, as GNOME apps do). The edit
// shortcuts (Ctrl+C, V, X, A, Z) are WebKitGTK's own.
func (a *app) key(keyval, state uint32) bool {
	const keyR, keyRUpper, keyQ, keyQUpper, keyF5 = 0x72, 0x52, 0x71, 0x51, 0xffc2
	ctrl := state&gdkControlMask != 0
	if ctrl && (keyval == keyQ || keyval == keyQUpper) {
		a.quit()
		return true
	}
	if (ctrl && (keyval == keyR || keyval == keyRUpper)) || keyval == keyF5 {
		if a.signedIn {
			webkitWebViewReload(a.view)
		} else {
			a.signIn()
		}
		return true
	}
	return false
}

// unhandledKey gets the keys the page did not handle: Ctrl+Z (undo) and Ctrl+Shift+Z
// or Ctrl+Y (redo), which WebKitGTK has no binding for.
func (a *app) unhandledKey(keyval, state uint32) bool {
	const keyZ, keyZUpper, keyY = 0x7a, 0x5a, 0x79
	if state&gdkControlMask == 0 {
		return false
	}
	switch {
	case (keyval == keyZ || keyval == keyZUpper) && state&gdkShiftMask != 0, keyval == keyY:
		webkitWebViewExecuteEditingCommand(a.view, "Redo")
	case keyval == keyZ:
		webkitWebViewExecuteEditingCommand(a.view, "Undo")
	default:
		return false
	}
	return true
}

// present brings the window forward; token is an xdg-activation token, if any.
func (a *app) present(token string) {
	if token != "" {
		gtkWindowSetStartupID(a.win, token)
	}
	gtkWindowPresent(a.win)
}

// quit saves the window's size and place and ends the main loop: closing the window
// quits the app on Linux.
func (a *app) quit() {
	st := host.LoadState(a.statePath)
	st.Maximized = gtkWindowIsMaximized(a.win) != 0
	if !st.Maximized {
		if a.lib.gtk4 {
			st.Width, st.Height = int(gtkWidgetGetWidth(a.win)), int(gtkWidgetGetHeight(a.win))
		} else {
			var w, h, x, y int32
			gtkWindowGetSize(a.win, &w, &h)
			st.Width, st.Height = int(w), int(h)
			// Wayland never tells a window where it is.
			if os.Getenv("WAYLAND_DISPLAY") == "" || os.Getenv("GDK_BACKEND") == "x11" {
				gtkWindowGetPosition(a.win, &x, &y)
				st.X, st.Y, st.Placed = int(x), int(y), true
			}
		}
	}
	if err := host.SaveState(a.statePath, st); err != nil {
		logf("window state: %v", err)
	}
	gMainLoopQuit(a.loop)
}

// page is the web view for host.Bridge.
type page struct{ a *app }

func (p page) MainURI() string { return goString(webkitWebViewGetURI(p.a.view)) }

func (p page) Present() { p.a.present("") }

func (p page) Eval(script string) {
	if script == "" {
		return
	}
	if hasEvaluateJavascript {
		webkitWebViewEvaluateJavascript(p.a.view, script, -1, 0, 0, 0, 0, 0)
	} else {
		webkitWebViewRunJavascript(p.a.view, script, 0, 0, 0)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// statusPage is the window's page while it signs in, or when it could not.
func statusPage(title, detail string) string {
	body := ""
	if detail != "" {
		body = "<p>" + strings.ReplaceAll(html.EscapeString(detail), "\n", "<br>") + "</p>"
	}
	return `<!doctype html><html><head><meta charset="utf-8"><title>Syre</title><style>
:root { color-scheme: light dark; }
body { margin: 0; height: 100vh; display: flex; flex-direction: column; align-items: center;
  justify-content: center; font: 15px system-ui, sans-serif; background: Canvas; color: CanvasText; }
h1 { font-size: 18px; font-weight: 600; margin: 0 0 8px; }
p { max-width: 36em; margin: 0 24px; text-align: center; opacity: .75; }
</style></head><body><h1>` + html.EscapeString(title) + `</h1>` + body + `</body></html>`
}
