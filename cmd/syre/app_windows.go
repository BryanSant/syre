package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/desktop"
	"github.com/BryanSant/syre/internal/setup"
	"github.com/BryanSant/syre/internal/winapp"
	"github.com/wailsapp/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// The Windows desktop app (SYR-MAZXQ): `syre app` shows the hub in a WebView2 window,
// in syre.exe itself (pure Go: the WebView2 bindings and loader are Go, and the loader
// finds the installed runtime's EmbeddedBrowserWebView.dll, so no WebView2Loader.dll).
// docs/design/desktop-app.md is the contract.

// desktopAppAvailable reports whether this machine can show the app's window: the
// WebView2 runtime is installed.
func desktopAppAvailable(string) bool { return webViewVersion() != "" }

// webViewVersion is the installed WebView2 runtime's version, "" without one.
func webViewVersion() string {
	if v := winapp.RuntimeVersion(readRegString); v != "" {
		return v
	}
	// No EdgeUpdate record (a runtime installed some other way): ask the loader,
	// which looks for the runtime's client DLL.
	v, err := webviewloader.GetAvailableCoreWebView2BrowserVersionString("")
	if err != nil {
		return ""
	}
	return v
}

func readRegString(hive winapp.Hive, key, name string) (string, bool) {
	root := registry.LOCAL_MACHINE
	if hive == winapp.CurrentUser {
		root = registry.CURRENT_USER
	}
	k, err := registry.OpenKey(root, key, registry.QUERY_VALUE)
	if err != nil {
		return "", false
	}
	defer k.Close()
	v, _, err := k.GetStringValue(name)
	return v, err == nil
}

// appDataDir holds the app's web data (WebView2\), window state and icon: <home>\app,
// like everything per-user in the Syre home.
func appDataDir(home string) string { return filepath.Join(home, "app") }

// runAppWindow shows Syre in a WebView2 window until the tray's Quit Syre or logoff.
func runAppWindow(ctx context.Context, out io.Writer, dir string) error {
	if !desktopAppAvailable(dir) {
		return errNoWebView
	}
	// The window, WebView2 (an STA) and the message loop live on this one OS thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	inst := winapp.InstanceFor(dir)
	mutex, err := windows.CreateMutex(nil, false, utf16(inst.Mutex))
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if mutex != 0 {
			windows.CloseHandle(mutex)
		}
		return showRunningApp(inst)
	}
	if err != nil {
		return fmt.Errorf("syre app: %w", err)
	}
	defer windows.CloseHandle(mutex)

	data := appDataDir(dir)
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	a := &app{
		ctx:   ctx,
		home:  dir,
		inst:  inst,
		data:  data,
		state: filepath.Join(data, "window.json"),
		ico:   filepath.Join(data, "syre.ico"),
	}
	a.openLog(out)
	defer a.closeLog()
	return a.run()
}

// showRunningApp tells the app already running for this home to show its window: the
// first instance may still be starting, so it looks for a few seconds.
func showRunningApp(inst winapp.Instance) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		if h := findWindow(inst.Class); h != 0 {
			var pid uint32
			procGetWindowThreadProcessId.Call(uintptr(h), uintptr(unsafe.Pointer(&pid)))
			// This process may hold the foreground right (it was just started from the
			// Start menu or a terminal); hand it on, so the window can come forward.
			procAllowSetForegroundWindow.Call(uintptr(pid))
			postMessage(h, wmShow, 0, 0)
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("syre app is already running, but its window did not show up")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// refreshAppHost brings the app host setup does not install itself up to date (none
// here: the window is syre.exe's own, which setup replaces).
func refreshAppHost(string) string { return "" }

// quitRunningApp asks any running Windows desktop app for home (including a hidden
// background window) to quit cleanly before `syre setup` upgrades binaries and relaunches
// the app with a freshly purged WebView2 cache.
func quitRunningApp(home string) {
	inst := winapp.InstanceFor(home)
	h := findWindow(inst.Class)
	if h == 0 {
		return
	}
	// Wait for the process itself to end (its handle is signalled), not just its window:
	// setup replaces the binaries it runs next.
	const wait = 3 * time.Second
	var pid uint32
	procGetWindowThreadProcessId.Call(uintptr(h), uintptr(unsafe.Pointer(&pid)))
	proc, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
	postMessage(h, winapp.MsgQuit, 0, 0)
	if err != nil {
		// An elevated app's process (and its threads) refuse a handle to a plain setup,
		// and Windows has no handle to wait on for another process's window: watch the
		// window go instead, for as long as the process wait would have taken.
		deadline := time.Now().Add(wait)
		for findWindow(inst.Class) != 0 && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		return
	}
	defer windows.CloseHandle(proc)
	_, _ = windows.WaitForSingleObject(proc, uint32(wait.Milliseconds()))
}

// app is one running desktop app.
type app struct {
	ctx        context.Context
	home, data string
	state, ico string
	inst       winapp.Instance
	hwnd       windows.HWND
	wndProc    uintptr
	quitting   bool
	runErr     error

	logMu   sync.Mutex
	logw    io.Writer
	logFile *os.File

	queueMu sync.Mutex
	queue   []func()

	// WebView2 (UI thread only).
	env        unsafe.Pointer // ICoreWebView2Environment
	controller unsafe.Pointer // ICoreWebView2Controller
	webview    unsafe.Pointer // ICoreWebView2
	handlers   []*comHandler
	link       desktop.Link // the hub the window signed in to ("" origin: not yet)
	loaded     bool         // a hub page finished loading
	pendingNav string       // a sign-in link waiting for the web view
	allowData  bool         // the next data: navigation is our own error page
	pendingURL string       // a toast click waiting for the page

	toasts chan desktop.Message

	// Custom title bar & Windows 11 Snap Layouts (HTMAXBUTTON), UI thread only.
	maxBtnRect struct{ x, y, w, h float64 }
	maxBtnDown bool
	subProc    uintptr
}

func (a *app) openLog(out io.Writer) {
	a.logw = io.Discard
	logs := filepath.Join(a.home, "logs")
	if os.MkdirAll(logs, 0o700) == nil {
		if f, err := os.OpenFile(filepath.Join(logs, "app.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			a.logFile = f
			a.logw = f
		}
	}
	if windowsConsole() {
		// Run from a terminal: say what happens there too (the file first: a
		// MultiWriter stops at the first writer that fails).
		a.logw = io.MultiWriter(a.logw, out)
	}
}

func (a *app) closeLog() {
	if a.logFile != nil {
		a.logFile.Close()
	}
}

func (a *app) logf(format string, args ...any) {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	fmt.Fprintf(a.logw, "%s "+format+"\n", append([]any{time.Now().Format(time.RFC3339)}, args...)...)
}

// windowsConsole reports whether syre has a console (a terminal, or the headless one
// the Start menu shortcut gives it).
func windowsConsole() bool {
	h, _, _ := procGetConsoleWindow.Call()
	return h != 0
}

func (a *app) run() error {
	// The app's own `syre open --json` never starts the app again (no loop).
	if err := os.Setenv(desktop.EnvApp, "1"); err != nil {
		return err
	}
	ensureHiddenConsole()
	procSetProcessDpiAwarenessContext.Call(dpiAwarenessPerMonitorV2)
	procSetCurrentProcessAppID.Call(uintptr(unsafe.Pointer(utf16(setup.AppUserModelID))))
	if err := windows.CoInitializeEx(0, coinitApartmentThreaded); err != nil {
		return fmt.Errorf("syre app: CoInitializeEx: %w", err)
	}
	defer windows.CoUninitialize()

	if err := writeIfChanged(a.ico, setup.ICO()); err != nil {
		a.logf("writing %s: %v", a.ico, err)
	}
	if err := a.createWindow(); err != nil {
		return err
	}
	a.setupToasts()
	a.logf("syre app %s: WebView2 %s, home %s", version, webViewVersion(), a.home)

	if err := a.createWebView(); err != nil {
		a.logf("WebView2 did not start: %v", err)
		a.destroy()
		return errNoWebView
	}
	go a.signIn()
	a.loop()
	return a.runErr
}

// ensureHiddenConsole gives a console-less syre app (started detached by syre open) a
// console without a window, so console programs it runs (schtasks, PowerShell) never
// open one of their own. Windows 11 24H2 and later; elsewhere it does nothing.
func ensureHiddenConsole() {
	if windowsConsole() || procAllocConsoleWithOptions.Find() != nil {
		return
	}
	// ALLOC_CONSOLE_OPTIONS{mode: ALLOC_CONSOLE_MODE_NO_WINDOW}
	opts := struct {
		Mode          uint32
		UseShowWindow int32
		ShowWindow    uint16
		_             uint16
	}{Mode: 2}
	var result uint32
	procAllocConsoleWithOptions.Call(uintptr(unsafe.Pointer(&opts)), uintptr(unsafe.Pointer(&result)))
}

func writeIfChanged(path string, b []byte) error {
	if have, err := os.ReadFile(path); err == nil && bytes.Equal(have, b) {
		return nil
	}
	return atomicfile.Write(path, b, 0o644)
}

// --- Running work on the UI thread ---

// post runs f on the UI thread (from any goroutine).
func (a *app) post(f func()) {
	a.queueMu.Lock()
	a.queue = append(a.queue, f)
	a.queueMu.Unlock()
	postMessage(a.hwnd, wmRun, 0, 0)
}

func (a *app) runQueued() {
	a.queueMu.Lock()
	q := a.queue
	a.queue = nil
	a.queueMu.Unlock()
	for _, f := range q {
		f()
	}
}

func (a *app) loop() {
	var m msg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

// --- The window ---

func (a *app) createWindow() error {
	inst, _, _ := procGetModuleHandleW.Call(0)
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	a.wndProc = windows.NewCallback(a.windowProc)
	wc := wndClassEx{
		Size:       uint32(unsafe.Sizeof(wndClassEx{})),
		WndProc:    a.wndProc,
		Instance:   windows.Handle(inst),
		Icon:       loadIcon(a.ico, systemMetric(smCxIcon), systemMetric(smCyIcon)),
		IconSm:     loadIcon(a.ico, systemMetric(smCxSmIcon), systemMetric(smCySmIcon)),
		Cursor:     windows.Handle(cursor),
		Background: 5 + 1, // COLOR_WINDOW + 1
		ClassName:  utf16(a.inst.Class),
	}
	if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		return fmt.Errorf("syre app: RegisterClassEx: %w", err)
	}
	w, h := winapp.DefaultWindow.Width, winapp.DefaultWindow.Height
	// The native caption displays the class icon and window controls without a title.
	hwnd, _, err := procCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(utf16(a.inst.Class))), 0,
		wsOverlappedWindow, cwUseDefault, cwUseDefault, uintptr(w), uintptr(h), 0, 0, inst, 0)
	if hwnd == 0 {
		return fmt.Errorf("syre app: CreateWindowEx: %w", err)
	}
	a.hwnd = windows.HWND(hwnd)
	extendFrame(a.hwnd)
	procSetWindowPos.Call(uintptr(a.hwnd), 0, 0, 0, 0, 0,
		swpFrameChanged|swpNoMove|swpNoSize|swpNoZOrder|swpNoActivate)

	// The first ShowWindow of a process takes the show state its starter asked for
	// (`syre open` starts the app hidden, the shortcut minimized): spend it here.
	showWindow(a.hwnd, swShowDefault)
	show := initialShowCmd(winapp.DefaultWindow.Maximized)
	if s, ok := winapp.LoadWindowState(a.state); ok {
		show = initialShowCmd(s.Maximized)
		if a.onScreen(s) {
			wp, _ := placement(a.hwnd)
			wp.NormalPosition = rect{int32(s.X), int32(s.Y), int32(s.X + s.Width), int32(s.Y + s.Height)}
			wp.ShowCmd = uint32(show)
			procSetWindowPlacement.Call(uintptr(a.hwnd), uintptr(unsafe.Pointer(&wp)))
		}
	}
	showWindow(a.hwnd, show)
	procSetForegroundWindow.Call(uintptr(a.hwnd))
	return nil
}

func initialShowCmd(maximized bool) int {
	if maximized {
		return swShowMaximized
	}
	return swShowNormal
}

// onScreen: a saved window on a monitor that is gone opens where Windows puts it.
func (a *app) onScreen(s winapp.WindowState) bool {
	r := rect{int32(s.X), int32(s.Y), int32(s.X + s.Width), int32(s.Y + s.Height)}
	m, _, _ := procMonitorFromRect.Call(uintptr(unsafe.Pointer(&r)), monitorDefaultToNull)
	return m != 0
}

func (a *app) saveWindowState() {
	wp, ok := placement(a.hwnd)
	if !ok {
		return
	}
	r := wp.NormalPosition
	s := winapp.WindowState{X: int(r.Left), Y: int(r.Top), Width: int(r.Right - r.Left), Height: int(r.Bottom - r.Top),
		Maximized: wp.ShowCmd == swShowMaximized || (wp.ShowCmd == 2 && wp.Flags&0x2 != 0)} // minimized from maximized
	if err := winapp.SaveWindowState(a.state, s); err != nil {
		a.logf("window state: %v", err)
	}
}

// showWindowFront shows the window (from the tray, a second launch or a toast click)
// and brings it to the foreground.
func (a *app) showWindowFront() {
	if r, _, _ := procIsIconic.Call(uintptr(a.hwnd)); r != 0 {
		showWindow(a.hwnd, swRestore)
	} else {
		showWindow(a.hwnd, swShow)
	}
	procSetForegroundWindow.Call(uintptr(a.hwnd))
	a.focusWebView()
}

// hide closes the window: the page keeps running, so its socket stays up and
// notifications still arrive. The Start menu shortcut, `syre open` or the tray's Open
// Syre shows it again; the tray's Quit Syre quits it (winapp.MsgQuit).
func (a *app) hide() {
	a.saveWindowState()
	showWindow(a.hwnd, swHide)
}

// quit leaves the app (the tray's Quit Syre, or Windows logging off).
func (a *app) quit() {
	if a.quitting {
		return
	}
	a.quitting = true
	if r, _, _ := procIsIconic.Call(uintptr(a.hwnd)); r == 0 {
		a.saveWindowState()
	}
	a.destroy()
}

func (a *app) destroy() {
	a.closeWebView()
	procDestroyWindow.Call(uintptr(a.hwnd))
}

func (a *app) windowProc(hwnd windows.HWND, m uint32, w, l uintptr) uintptr {
	switch m {
	case wmRun:
		a.runQueued()
		return 0
	case wmShow:
		a.showWindowFront()
		// `syre open --path` (the tray) left a deep link for the running app.
		if path := desktop.TakeOpenPath(a.home); path != "" {
			a.openInPage(path)
		}
		return 0
	case winapp.MsgQuit:
		// The tray's Quit Syre stopped the hub: leave too.
		a.quit()
		return 0
	case wmNcCalcSize:
		if w != 0 {
			params := *(**ncCalcSizeParams)(unsafe.Pointer(&l))
			if isZoomed(hwnd) {
				if work, ok := monitorWorkArea(hwnd); ok {
					params.Rgrc[0] = work
				} else {
					b := frameBorderPx(hwnd)
					params.Rgrc[0].Left += b
					params.Rgrc[0].Top += b
					params.Rgrc[0].Right -= b
					params.Rgrc[0].Bottom -= b
				}
			}
			return 0
		}
	case wmNcHitTest:
		if ht, ok := a.hitTest(hwnd, l); ok {
			return ht
		}
	case wmNcLButtonDown:
		if w == htMaxButton {
			a.maxBtnDown = true
			return 0
		}
	case wmNcLButtonUp:
		if w == htMaxButton {
			down := a.maxBtnDown
			a.maxBtnDown = false
			if down {
				a.WindowMaximize()
			}
			return 0
		}
	case wmSize:
		if w != sizeMinimized {
			a.resizeWebView()
		}
		if a.loaded && (w == sizeMaximized || w == sizeRestored) {
			a.Eval(winapp.WindowStateEvent(w == sizeMaximized))
		}
		return 0
	case wmMove:
		a.windowMoved()
	case wmActivate:
		if loWord(w) != 0 {
			a.focusWebView()
		}
	case wmGetMinMaxInfo:
		mmi := *(**minMaxInfo)(unsafe.Pointer(&l)) // lParam points to it
		mmi.MinTrackSize = point{winapp.MinWidth, winapp.MinHeight}
		return 0
	case wmDpiChanged:
		r := *(**rect)(unsafe.Pointer(&l)) // the suggested window rect
		procSetWindowPos.Call(uintptr(hwnd), 0, uintptr(r.Left), uintptr(r.Top),
			uintptr(r.Right-r.Left), uintptr(r.Bottom-r.Top), swpNoZOrder|swpNoActivate)
		return 0
	case wmClose:
		a.hide()
		return 0
	case wmQueryEndSess:
		return 1
	case wmEndSession:
		if w != 0 {
			a.quit()
		}
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(m), w, l)
	return r
}

// hitTest implements resize borders, Windows 11 Snap Layouts (HTMAXBUTTON over the
// web-drawn maximize button), and caption dragging for the extended client frame.
func (a *app) hitTest(hwnd windows.HWND, l uintptr) (uintptr, bool) {
	if ht, ok := a.resizeHitTest(hwnd, l); ok {
		return ht, true
	}
	if a.isInMaxButton(hwnd, l) {
		return htMaxButton, true
	}

	// WebView2's IsNonClientRegionSupportEnabled forwards WM_NCHITTEST to us for
	// app-region: drag areas; returning HTCAPTION enables native drag, double-click
	// maximize, Aero Snap, and the right-click system menu.
	pt := a.clientPoint(hwnd, l)
	scale := float64(getDpi(hwnd)) / 96.0
	if pt.Y >= 0 && pt.Y < int32(56*scale) {
		return htCaption, true
	}
	return htClient, true
}

func (a *app) clientPoint(hwnd windows.HWND, l uintptr) point {
	pt := point{X: int32(int16(l & 0xFFFF)), Y: int32(int16((l >> 16) & 0xFFFF))}
	procScreenToClient.Call(uintptr(hwnd), uintptr(unsafe.Pointer(&pt)))
	return pt
}

func (a *app) resizeHitTest(hwnd windows.HWND, l uintptr) (uintptr, bool) {
	if isZoomed(hwnd) {
		return 0, false
	}
	pt := a.clientPoint(hwnd, l)
	cr := clientRect(hwnd)
	b := frameBorderPx(hwnd)
	if b < 6 {
		b = 6
	}
	left := pt.X < b
	right := pt.X >= cr.Right-b
	top := pt.Y < b
	bottom := pt.Y >= cr.Bottom-b
	switch {
	case top && left:
		return htTopLeft, true
	case top && right:
		return htTopRight, true
	case bottom && left:
		return htBottomLeft, true
	case bottom && right:
		return htBottomRight, true
	case left:
		return htLeft, true
	case right:
		return htRight, true
	case top:
		return htTop, true
	case bottom:
		return htBottom, true
	}
	return 0, false
}

func (a *app) isInMaxButton(hwnd windows.HWND, l uintptr) bool {
	if a.maxBtnRect.w <= 0 || a.maxBtnRect.h <= 0 {
		return false
	}
	pt := a.clientPoint(hwnd, l)
	scale := float64(getDpi(hwnd)) / 96.0
	x0 := int32(a.maxBtnRect.x * scale)
	y0 := int32(a.maxBtnRect.y * scale)
	x1 := int32((a.maxBtnRect.x + a.maxBtnRect.w) * scale)
	y1 := int32((a.maxBtnRect.y + a.maxBtnRect.h) * scale)
	return pt.X >= x0 && pt.X < x1 && pt.Y >= y0 && pt.Y < y1
}

// subclassWebViewChild subclasses WebView2's in-process Chrome_WidgetWin_0 child HWND
// so WM_NCHITTEST returns HTTRANSPARENT over the maximize button and resize borders,
// letting a.hwnd return HTMAXBUTTON for Windows 11 Snap Layouts.
func (a *app) subclassWebViewChild() {
	child := findChildWindow(a.hwnd, "Chrome_WidgetWin_0")
	if child == 0 || procSetWindowSubclass.Find() != nil {
		return
	}
	if a.subProc == 0 {
		a.subProc = windows.NewCallback(a.webViewChildProc)
	}
	procSetWindowSubclass.Call(uintptr(child), a.subProc, 1, 0)
}

func (a *app) webViewChildProc(hwnd windows.HWND, m uint32, w, l, _, _ uintptr) uintptr {
	if m == wmNcHitTest {
		if _, ok := a.resizeHitTest(a.hwnd, l); ok {
			return htTransparent
		}
		if a.isInMaxButton(a.hwnd, l) {
			return htTransparent
		}
	}
	r, _, _ := procDefSubclassProc.Call(uintptr(hwnd), uintptr(m), w, l)
	return r
}

// --- winapp.WindowHost ---

func (a *app) WindowDrag() {
	procReleaseCapture.Call()
	procSendMessageW.Call(uintptr(a.hwnd), wmNcLButtonDown, htCaption, 0)
}

func (a *app) WindowDoubleClick() { a.WindowMaximize() }

func (a *app) WindowMinimize() { showWindow(a.hwnd, swMinimize) }

func (a *app) WindowMaximize() {
	if isZoomed(a.hwnd) {
		showWindow(a.hwnd, swRestore)
	} else {
		showWindow(a.hwnd, swShowMaximized)
	}
}

func (a *app) WindowClose() { postMessage(a.hwnd, wmClose, 0, 0) }

func (a *app) SetMaxButtonRect(x, y, w, h float64) {
	a.maxBtnRect = struct{ x, y, w, h float64 }{x: x, y: y, w: w, h: h}
}
