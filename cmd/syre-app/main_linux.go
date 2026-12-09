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
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/BryanSant/syre/cmd/syre-app/internal/host"
	"github.com/BryanSant/syre/internal/desktop"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/BryanSant/syre/internal/textutil"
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

	// Overlay title bar state (GTK 4 on GNOME/Budgie/Pantheon).
	overlay        bool
	controlsStart  uintptr
	controlsEnd    uintptr
	titleBarHeight float64
	lastInsetLeft  int
	lastInsetRight int
	lastFullScreen bool
	lastPress      struct {
		device uintptr
		x, y   float64
		time   uint32
		ok     bool
	}

	statePath string
	signedIn  bool // the window got a sign-in link
	signingIn bool

	mu    sync.Mutex
	queue []func()
}

const (
	defaultTitleBarHeight = 48.0 // mode-shell header (h-12 / 3rem) until titleBarHeight arrives
	titleBarEdgeMargin    = 6    // px between window edge and GtkWindowControls
	titleBarInnerGap      = 8    // px between GtkWindowControls and web header controls
)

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
	// Filter WebKitGTK's built-in context menu down to spelling fixes only, and fall
	// back to Syre's HTML edit menu when no spelling items exist. WebKitGTK 6.0 passes
	// (view, menu, hit_test, data); 4.x passes (view, menu, event, hit_test, data).
	cbContextMenu6 = purego.NewCallback(func(_, menu, hitTest, _ uintptr) uintptr {
		return gbool(theApp.onContextMenu(menu, hitTest))
	})
	cbContextMenu4 = purego.NewCallback(func(_, menu, _, hitTest, _ uintptr) uintptr {
		return gbool(theApp.onContextMenu(menu, hitTest))
	})
	// GTK 4 overlay title bar callbacks.
	cbLegacyEvent    = purego.NewCallback(func(_, event, _ uintptr) uintptr { theApp.onLegacyEvent(event); return 0 })
	cbTitleBarNotify = purego.NewCallback(func(_, _, _ uintptr) uintptr { theApp.layoutTitleBar(true, false); return 0 })
	cbLoadChanged    = purego.NewCallback(func(_, event, _ uintptr) uintptr {
		if int(event) == webkitLoadFinished {
			theApp.layoutTitleBar(true, true)
		}
		return 0
	})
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
	if err := a.initGTK(); err != nil {
		return err
	}
	a.loop = gMainLoopNew(0, 0)

	dirs := a.prepareDirs()
	st := host.LoadState(a.statePath)
	a.makeWindow(st)
	titleBarCfg := a.makeTitleBar()
	ucm := a.newUserContent(titleBarCfg)
	if err := a.makeView(dirs, ucm); err != nil {
		return err
	}
	a.configureView()
	a.connectView()
	logf("WebKitGTK %s (%s), version %s, overlay=%v", lib.api, lib.file, version, a.overlay)

	webkitWebViewLoadHTML(a.view, statusPage("Starting Syre…", "", a.overlay), "about:blank")
	a.signIn()
	return nil
}

// initGTK names the app and opens the display with GTK 4 or 3.
func (a *app) initGTK() error {
	gSetPrgname("syre") // the Wayland app_id and X11 WM_CLASS: syre.desktop's StartupWMClass
	gSetApplicationName("Syre")
	// Only DISPLAY: X11. GDK would otherwise try Wayland's default socket, wayland-0,
	// and show the window on another session's desktop.
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("GDK_BACKEND") == "" {
		gdkSetAllowedBackends("x11")
	}
	if a.lib.gtk4 {
		if gtk4InitCheck() == 0 {
			return fmt.Errorf("GTK 4 could not open the display")
		}
	} else {
		gdkSetProgramClass("syre")
		if gtk3InitCheck(0, 0) == 0 {
			return fmt.Errorf("GTK 3 could not open the display")
		}
	}
	return nil
}

// prepareDirs makes the app's state, data and cache directories (purging the cache for
// a new syre build) and sets the window state's file.
func (a *app) prepareDirs() host.Dirs {
	home, _ := os.UserHomeDir()
	dirs := host.UserDirs(os.Getenv, home)
	// Purge WebKitGTK's HTTP disk cache whenever the installed syre binary changes
	// while keeping dirs.Data (cookies, localStorage) intact.
	stamp := desktop.BuildStamp(version, a.syre)
	stampFile := filepath.Join(dirs.State, "cache-epoch")
	if desktop.CacheEpochChanged(stampFile, stamp) {
		logf("purging WebKitGTK cache for build %s", stamp)
		_ = os.RemoveAll(dirs.Cache)
		_ = desktop.WriteCacheEpoch(stampFile, stamp)
	}
	for _, d := range []string{dirs.State, dirs.Data, dirs.Cache} {
		_ = os.MkdirAll(d, 0o700)
	}
	a.statePath = host.StateFile(dirs.State)
	return dirs
}

// makeWindow makes the top-level window at its saved size (and place, on GTK 3).
func (a *app) makeWindow(st host.WindowState) {
	if a.lib.gtk4 {
		a.win = gtk4WindowNew()
	} else {
		a.win = gtk3WindowNew(0) // GTK_WINDOW_TOPLEVEL
	}
	gtkWindowSetTitle(a.win, "Syre")
	gtkWindowSetIconName(a.win, "syre")
	gtkWindowSetDefaultSize(a.win, int32(st.Width), int32(st.Height))
	if st.Placed && !a.lib.gtk4 {
		gtkWindowMove(a.win, int32(st.X), int32(st.Y))
	}
	if st.Maximized {
		gtkWindowMaximize(a.win)
	}
}

// makeTitleBar sets up the overlay title bar where the desktop supports it, and returns
// its config for the page (nil: none).
func (a *app) makeTitleBar() map[string]any {
	a.titleBarHeight = defaultTitleBarHeight
	a.overlay = a.lib.gtk4 && hasGTK4Overlay && host.SupportsGTK4TitleBar(os.Getenv)
	if !a.overlay {
		return nil
	}
	// Hidden empty titlebar keeps GTK 4 CSD (rounded corners, drop shadow,
	// resize borders) while taking 0px at the top of the window.
	emptyTitlebar := gtkBoxNew(gtkOrientationHorizontal, 0)
	gtkWidgetSetVisible(emptyTitlebar, 0)
	gtkWindowSetTitlebar(a.win, emptyTitlebar)

	a.controlsStart = gtkWindowControlsNew(gtkPackStart)
	gtkWidgetSetHalign(a.controlsStart, gtkAlignStart)
	gtkWidgetSetValign(a.controlsStart, gtkAlignStart)
	gtkWidgetSetMarginStart(a.controlsStart, titleBarEdgeMargin)

	a.controlsEnd = gtkWindowControlsNew(gtkPackEnd)
	gtkWidgetSetHalign(a.controlsEnd, gtkAlignEnd)
	gtkWidgetSetValign(a.controlsEnd, gtkAlignStart)
	gtkWidgetSetMarginEnd(a.controlsEnd, titleBarEdgeMargin)

	a.layoutTitleBar(false, false)
	return map[string]any{
		"style":      "overlay",
		"insetLeft":  a.lastInsetLeft,
		"insetRight": a.lastInsetRight,
	}
}

// newUserContent makes the web view's user content manager: the injected host script
// and the "syre" script message handler.
func (a *app) newUserContent(titleBarCfg map[string]any) uintptr {
	ucm := webkitUserContentManagerNew()
	inject := desktop.InjectScriptWithOptions("linux", "webkit", version, desktop.HostOptions{
		TitleBar:       titleBarCfg,
		SpellCheckMenu: hasSpellCheckMenu,
	})
	script := webkitUserScriptNew(inject, injectTopFrame, injectAtDocumentStart, 0, 0)
	webkitUserContentManagerAddScript(ucm, script)
	webkitUserScriptUnref(script)
	connect(ucm, "script-message-received::syre", cbScriptMessage)
	if a.lib.gtk4 {
		webkitRegisterScriptMessageHandler6(ucm, "syre", 0)
	} else {
		webkitRegisterScriptMessageHandler4(ucm, "syre")
	}
	return ucm
}

// makeView makes the web view with persistent data, cache and cookies in dirs.
func (a *app) makeView(dirs host.Dirs, ucm uintptr) error {
	cookies := dirs.Data + "/cookies.sqlite"
	if a.lib.gtk4 {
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
		return fmt.Errorf("WebKitGTK %s could not make a web view", a.lib.api)
	}
	return nil
}

// configureView sets the web view's settings and spell checking, and makes the bridge
// to the page.
func (a *app) configureView() {
	settings := webkitWebViewGetSettings(a.view)
	webkitSettingsSetUserAgentWithAppInfo(settings, "SyreDesktop", version)
	if version == "dev" || os.Getenv("SYRE_APP_INSPECTOR") != "" {
		webkitSettingsSetEnableDeveloperExtras(settings, 1)
	}
	if webkitSettingsSetBackForwardGestures != nil {
		webkitSettingsSetBackForwardGestures(settings, 0)
	}
	a.enableSpellChecking()

	a.bridge = &host.Bridge{
		Page: page{a},
		Notifier: host.NewNotifications(func(url, token string) {
			a.onMain(func() {
				a.present(token)
				a.bridge.NotificationClicked(url)
			})
		}),
		OpenExternal:      desktop.OpenDefault,
		WindowDrag:        a.windowDrag,
		WindowDoubleClick: a.windowDoubleClick,
		TitleBarHeight:    a.setTitleBarHeight,
		HardReload: func() {
			logf("hard reloading page (bypassing WebKitGTK cache)")
			webkitWebViewReloadBypassCache(a.view)
		},
		Logf: logf,
	}
}

// connectView connects the web view's and window's signals, puts the view in the
// window and shows it.
func (a *app) connectView() {
	connect(a.view, "decide-policy", cbDecidePolicy)
	connect(a.view, "create", cbCreate)
	connect(a.view, "web-process-terminated", cbProcessTerminated)
	if a.lib.gtk4 {
		connect(a.view, "context-menu", cbContextMenu6)
	} else {
		connect(a.view, "context-menu", cbContextMenu4)
	}
	if !a.lib.gtk4 {
		connect(a.win, "key-press-event", cbKeyPress3)
		gSignalConnectData(a.win, "key-press-event", cbKeyUnhandled3, 0, 0, gConnectAfter)
		connect(a.win, "delete-event", cbDeleteEvent3)
		gtkContainerAdd(a.win, a.view)
		gtkWidgetShowAll(a.win)
		return
	}
	ctrl := gtkEventControllerKeyNew()
	gtkEventControllerSetPropagationPhase(ctrl, gtkPhaseCapture)
	connect(ctrl, "key-pressed", cbKeyPressed4)
	gtkWidgetAddController(a.win, ctrl)
	after := gtkEventControllerKeyNew() // the bubble phase: after the web view
	connect(after, "key-pressed", cbKeyUnhandled4)
	gtkWidgetAddController(a.win, after)
	connect(a.win, "close-request", cbCloseRequest4)
	if a.overlay {
		a.connectOverlay()
	} else {
		gtkWindowSetChild(a.win, a.view)
	}
	gtkWindowPresent(a.win)
}

// connectOverlay puts the web view and the window controls in an overlay as the
// window's child, and connects what lays the title bar out again (GTK 4).
func (a *app) connectOverlay() {
	legacy := gtkEventControllerLegacyNew()
	gtkEventControllerSetPropagationPhase(legacy, gtkPhaseCapture)
	connect(legacy, "event", cbLegacyEvent)
	gtkWidgetAddController(a.view, legacy)

	overlay := gtkOverlayNew()
	gtkOverlaySetChild(overlay, a.view)
	gtkOverlayAddOverlay(overlay, a.controlsStart)
	gtkOverlayAddOverlay(overlay, a.controlsEnd)
	gtkWindowSetChild(a.win, overlay)

	connect(a.controlsStart, "notify::empty", cbTitleBarNotify)
	connect(a.controlsEnd, "notify::empty", cbTitleBarNotify)
	connect(a.win, "notify::fullscreened", cbTitleBarNotify)
	connect(a.view, "notify::zoom-level", cbTitleBarNotify)
	connect(a.view, "load-changed", cbLoadChanged)
	if settings := gtkSettingsGetDefault(); settings != 0 {
		connect(settings, "notify::gtk-decoration-layout", cbTitleBarNotify)
	}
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
					webkitWebViewLoadHTML(a.view, statusPage("Syre could not start", err.Error()+"\n\nPress Ctrl+R to try again.", a.overlay), "about:blank")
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
		logf("ignored a navigation to %q", textutil.EllipsizeBytes(uri, 200))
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
	logf("message %s", textutil.EllipsizeBytes(s, 200))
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
			webkitWebViewReloadBypassCache(a.view)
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

// enableSpellChecking turns on WebKitGTK's Enchant-backed spell checker using the
// user's POSIX locale (WebKitGTK defaults spell checking to off).
func (a *app) enableSpellChecking() {
	if !hasSpellCheck || a.view == 0 {
		return
	}
	ctx := webkitWebViewGetContext(a.view)
	if ctx == 0 {
		return
	}
	langs := host.SpellCheckLanguages(os.Getenv)
	bufs := make([][]byte, len(langs))
	ptrs := make([]uintptr, len(langs)+1)
	for i, l := range langs {
		b := append([]byte(l), 0)
		bufs[i] = b
		ptrs[i] = uintptr(unsafe.Pointer(&b[0]))
	}
	webkitWebContextSetSpellCheckingLangs(ctx, uintptr(unsafe.Pointer(&ptrs[0])))
	runtime.KeepAlive(bufs)
	runtime.KeepAlive(ptrs)
	webkitWebContextSetSpellChecking(ctx, 1)
}

// onContextMenu filters WebKitGTK's context menu down to spelling fixes only on
// editable targets. Returns true to suppress the native menu, false to show the
// filtered spelling menu. When no spelling items exist on an editable target, asks
// the page to show Syre's HTML edit menu instead.
func (a *app) onContextMenu(menu, hitTest uintptr) bool {
	if !hasSpellCheckMenu || menu == 0 {
		return true
	}
	if hitTest == 0 || webkitHitTestResultContextIsEditable(hitTest) == 0 {
		return true
	}
	n := webkitContextMenuGetNItems(menu)
	items := make([]uintptr, n)
	kinds := make([]desktop.MenuItemKind, n)
	for i := uint32(0); i < n; i++ {
		item := webkitContextMenuGetItemAtPosition(menu, i)
		items[i] = item
		if item == 0 {
			continue
		}
		kinds[i] = host.ClassifyWebKitContextMenuAction(
			webkitContextMenuItemGetStockAction(item),
			webkitContextMenuItemIsSeparator(item) != 0,
		)
	}
	removeDesc, kept := desktop.FilterSpellingMenuItems(kinds)
	if kept > 0 {
		for _, idx := range removeDesc {
			if items[idx] != 0 {
				webkitContextMenuRemove(menu, items[idx])
			}
		}
		return false
	}
	if a.bridge != nil {
		a.onMain(func() { a.bridge.Page.Eval(desktop.ContextMenuFallbackEvent()) })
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

// onLegacyEvent captures the last left-button press on the web view (in the capture
// phase, before WebKitGTK consumes it) so windowDrag has the device, surface
// coordinates and Wayland/X11 timestamp that gdk_toplevel_begin_move requires.
func (a *app) onLegacyEvent(event uintptr) {
	if event == 0 || gdkEventGetEventType(event) != gdkButtonPress {
		return
	}
	if gdkButtonEventGetButton(event) != 1 {
		return
	}
	var x, y float64
	if gdkEventGetPosition(event, &x, &y) == 0 {
		return
	}
	a.lastPress.device = gdkEventGetDevice(event)
	a.lastPress.x = x
	a.lastPress.y = y
	a.lastPress.time = gdkEventGetTime(event)
	a.lastPress.ok = a.lastPress.device != 0
}

// windowDrag starts an interactive window move from the last captured press.
func (a *app) windowDrag() {
	if !a.overlay || !a.lastPress.ok || a.lastPress.device == 0 {
		return
	}
	surface := gtkNativeGetSurface(a.win)
	if surface == 0 {
		return
	}
	gdkToplevelBeginMove(surface, a.lastPress.device, 1, a.lastPress.x, a.lastPress.y, a.lastPress.time)
}

// windowDoubleClick applies the desktop's gtk-titlebar-double-click action.
func (a *app) windowDoubleClick() {
	if !a.overlay {
		return
	}
	var setting string
	if s := gtkSettingsGetDefault(); s != 0 {
		var p uintptr
		gObjectGetPtr(s, "gtk-titlebar-double-click", &p, 0)
		if p != 0 {
			setting = goString(p)
			gFree(p)
		}
	}
	switch host.ParseDoubleClickAction(setting) {
	case host.DoubleClickToggleMaximize:
		if gtkWindowIsMaximized(a.win) != 0 {
			gtkWindowUnmaximize(a.win)
		} else {
			gtkWindowMaximize(a.win)
		}
	case host.DoubleClickMinimize:
		gtkWindowMinimize(a.win)
	case host.DoubleClickNone:
	}
}

func (a *app) setTitleBarHeight(h float64) {
	if !a.overlay || h == a.titleBarHeight {
		return
	}
	a.titleBarHeight = h
	a.layoutTitleBar(true, false)
}

func (a *app) zoomLevel() float64 {
	if a.view != 0 && webkitWebViewGetZoomLevel != nil {
		if z := webkitWebViewGetZoomLevel(a.view); z > 0 {
			return z
		}
	}
	return 1
}

// layoutTitleBar positions GtkWindowControls vertically within the page's title bar,
// computes CSS-pixel insets for each side that has buttons, and notifies the page
// when the insets or fullscreen state change (or when force is true, on page load).
func (a *app) layoutTitleBar(notify, force bool) {
	if !a.overlay {
		return
	}
	fullScreen := gtkWindowIsFullscreen(a.win) != 0
	var insetLeft, insetRight int
	if fullScreen {
		gtkWidgetSetVisible(a.controlsStart, 0)
		gtkWidgetSetVisible(a.controlsEnd, 0)
	} else {
		zoom := a.zoomLevel()
		barPx := a.titleBarHeight * zoom
		place := func(ctrl uintptr) int {
			if ctrl == 0 || gtkWindowControlsGetEmpty(ctrl) != 0 {
				if ctrl != 0 {
					gtkWidgetSetVisible(ctrl, 0)
				}
				return 0
			}
			gtkWidgetSetVisible(ctrl, 1)
			var minW, natW, minH, natH int32
			gtkWidgetMeasure(ctrl, gtkOrientationHorizontal, -1, &minW, &natW, nil, nil)
			gtkWidgetMeasure(ctrl, gtkOrientationVertical, -1, &minH, &natH, nil, nil)
			marginTop := int32(math.Round((barPx - float64(natH)) / 2))
			if marginTop < 0 {
				marginTop = 0
			}
			gtkWidgetSetMarginTop(ctrl, marginTop)
			if natW <= 0 {
				return 0
			}
			return int(math.Ceil(float64(natW+titleBarEdgeMargin+titleBarInnerGap) / zoom))
		}
		insetLeft = place(a.controlsStart)
		insetRight = place(a.controlsEnd)
	}

	changed := insetLeft != a.lastInsetLeft || insetRight != a.lastInsetRight || fullScreen != a.lastFullScreen
	a.lastInsetLeft = insetLeft
	a.lastInsetRight = insetRight
	a.lastFullScreen = fullScreen
	if notify && a.view != 0 && (changed || force) {
		page{a}.Eval(desktop.EventScript(map[string]any{
			"type":       desktop.EvWindow,
			"insetLeft":  insetLeft,
			"insetRight": insetRight,
			"fullScreen": fullScreen,
		}))
	}
}

// statusPage is the window's page while it signs in, or when it could not.
func statusPage(title, detail string, overlay bool) string {
	body := ""
	if detail != "" {
		body = "<p>" + strings.ReplaceAll(html.EscapeString(detail), "\n", "<br>") + "</p>"
	}
	dragScript := ""
	if overlay {
		dragScript = `<script>addEventListener('mousedown',e=>{if(e.button===0&&e.clientY<39){e.preventDefault();webkit.messageHandlers.syre.postMessage(JSON.stringify({type:e.detail===2?'windowDoubleClick':'windowDrag'}))}})</script>`
	}
	return `<!doctype html><html><head><meta charset="utf-8"><title>Syre</title><style>
:root { color-scheme: light dark; }
body { margin: 0; height: 100vh; display: flex; flex-direction: column; align-items: center;
  justify-content: center; font: 15px system-ui, sans-serif; background: Canvas; color: CanvasText; }
h1 { font-size: 18px; font-weight: 600; margin: 0 0 8px; }
p { max-width: 36em; margin: 0 24px; text-align: center; opacity: .75; }
</style></head><body>` + dragScript + `<h1>` + html.EscapeString(title) + `</h1>` + body + `</body></html>`
}
