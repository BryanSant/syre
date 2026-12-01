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
// like everything per-user in the Syre home. (Not %LOCALAPPDATA%\Syre: that is where
// older versions kept syred's files, and syrehome.MigrateDefault moves whatever is
// there into the home.)
func appDataDir(home string) string { return filepath.Join(home, "app") }

// runAppWindow shows Syre in a WebView2 window until the user quits from the tray.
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

// app is one running desktop app.
type app struct {
	ctx               context.Context
	home, data        string
	state, ico        string
	inst              winapp.Instance
	hwnd              windows.HWND
	wndProc           uintptr
	tray              notifyIconData
	taskbarCreatedMsg uint32
	quitting          bool
	runErr            error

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
	os.Setenv(desktop.EnvApp, "1")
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
	a.addTray()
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
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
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
	a.taskbarCreatedMsg = registerWindowMessage("TaskbarCreated")

	// The first ShowWindow of a process takes the show state its starter asked for
	// (`syre open` starts the app hidden, the shortcut minimized): spend it here.
	showWindow(a.hwnd, swShowDefault)
	show := swShowNormal
	if s, ok := winapp.LoadWindowState(a.state); ok && a.onScreen(s) {
		wp, _ := placement(a.hwnd)
		wp.NormalPosition = rect{int32(s.X), int32(s.Y), int32(s.X + s.Width), int32(s.Y + s.Height)}
		wp.ShowCmd = swShowNormal
		if s.Maximized {
			wp.ShowCmd = swShowMaximized
			show = swShowMaximized
		}
		procSetWindowPlacement.Call(uintptr(a.hwnd), uintptr(unsafe.Pointer(&wp)))
	}
	showWindow(a.hwnd, show)
	procSetForegroundWindow.Call(uintptr(a.hwnd))
	return nil
}

// onScreen: a saved window on a monitor that is gone opens where Windows puts it.
func (a *app) onScreen(s winapp.WindowState) bool {
	r := rect{int32(s.X), int32(s.Y), int32(s.X + s.Width), int32(s.Y + s.Height)}
	m, _, _ := procMonitorFromRect.Call(uintptr(unsafe.Pointer(&r)), monitorDefaultToNull)
	return m != 0
}

func registerWindowMessage(name string) uint32 {
	r, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(utf16(name))))
	return uint32(r)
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

// hide closes the window to the tray: the page keeps running, so its socket stays up
// and notifications still arrive.
func (a *app) hide() {
	a.saveWindowState()
	showWindow(a.hwnd, swHide)
}

// quit leaves the app (the tray's Quit, or Windows logging off).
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
	a.removeTray()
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
	case wmTray:
		switch loWord(l) {
		case wmLButtonUp, ninSelect, ninKeySelect:
			a.showWindowFront()
		case wmRButtonUp, wmContextMenu:
			a.trayMenu()
		}
		return 0
	case wmCommand:
		switch loWord(w) {
		case menuOpen:
			a.showWindowFront()
		case menuQuit:
			a.quit()
		}
		return 0
	case wmSize:
		if w != sizeMinimized {
			a.resizeWebView()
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
	default:
		if m == a.taskbarCreatedMsg && m != 0 {
			// Explorer restarted: the tray icon is gone with it.
			a.addTray()
		}
	}
	r, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(m), w, l)
	return r
}

// --- The tray icon ---

const (
	menuOpen = 1
	menuQuit = 2
)

func (a *app) addTray() {
	a.tray = notifyIconData{
		Size:            uint32(unsafe.Sizeof(notifyIconData{})),
		Wnd:             a.hwnd,
		ID:              1,
		Flags:           nifMessage | nifIcon | nifTip | nifShowTip,
		CallbackMessage: wmTray,
		Icon:            loadIcon(a.ico, systemMetric(smCxSmIcon), systemMetric(smCySmIcon)),
	}
	tip, _ := windows.UTF16FromString("Syre")
	copy(a.tray.Tip[:], tip)
	if r, _, err := procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&a.tray))); r == 0 {
		a.logf("tray icon: %v", err)
	}
	a.tray.Version = notifyIconVersion4
	procShellNotifyIconW.Call(nimSetVersion, uintptr(unsafe.Pointer(&a.tray)))
}

func (a *app) removeTray() {
	if a.tray.Size != 0 {
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&a.tray)))
		a.tray.Size = 0
	}
}

func (a *app) trayMenu() {
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)
	procAppendMenuW.Call(menu, mfString, menuOpen, uintptr(unsafe.Pointer(utf16("Open Syre"))))
	procAppendMenuW.Call(menu, mfSeparator, 0, 0)
	procAppendMenuW.Call(menu, mfString, menuQuit, uintptr(unsafe.Pointer(utf16("Quit"))))
	procSetMenuDefaultItem.Call(menu, menuOpen, 0) // bold, as the click does
	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	// The menu closes when the user clicks elsewhere only if the window is in front.
	procSetForegroundWindow.Call(uintptr(a.hwnd))
	cmd, _, _ := procTrackPopupMenu.Call(menu, tpmRightButton|tpmBottomAlign|tpmReturnCmd,
		uintptr(pt.X), uintptr(pt.Y), 0, uintptr(a.hwnd), 0)
	postMessage(a.hwnd, wmNull, 0, 0)
	if cmd != 0 {
		postMessage(a.hwnd, wmCommand, cmd, 0)
	}
}
