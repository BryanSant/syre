package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/BryanSant/syre/internal/desktop"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/winapp"
	"github.com/wailsapp/go-webview2/webviewloader"
)

// The WebView2 side of the Windows app: the environment and controller, the
// navigation policy (desktop.Decide), the page's messages and the injected script.
// Every callback here runs on the UI thread (WebView2 calls back on the STA that made
// it, from the message loop).

func (a *app) createWebView() error {
	udf := filepath.Join(a.data, "WebView2")
	a.purgeCacheIfUpdated(udf)
	return webviewloader.CreateCoreWebView2EnvironmentWithOptions(a,
		webviewloader.WithUserDataFolder(udf),
		webviewloader.WithAdditionalBrowserArguments(devBrowserArgs()))
}

// purgeCacheIfUpdated clears WebView2's HTTP/code/SW cache directories before the
// browser process opens them whenever syre.exe has been upgraded or rebuilt. Cookies
// and localStorage are preserved.
func (a *app) purgeCacheIfUpdated(udf string) {
	exe, _ := os.Executable()
	stamp := desktop.BuildStamp(version, exe)
	stampFile := filepath.Join(a.data, "cache-epoch")
	if !desktop.CacheEpochChanged(stampFile, stamp) {
		return
	}
	a.logf("purging WebView2 cache for build %s", stamp)
	if err := desktop.PurgeWebView2Cache(udf); err != nil {
		a.logf("WebView2 cache purge: %v", err)
	}
	if err := desktop.WriteCacheEpoch(stampFile, stamp); err != nil {
		a.logf("writing cache epoch: %v", err)
	}
}

// devBrowserArgs: a development build opens the page to the Chrome DevTools Protocol
// on $SYRE_APP_DEBUG_PORT (loopback), for the inspector and for driving the window in
// tests. (WebView2's own WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS is ignored by the
// loader.)
func devBrowserArgs() string {
	port, err := strconv.Atoi(os.Getenv("SYRE_APP_DEBUG_PORT"))
	if version != "dev" || err != nil || port <= 0 || port > 65535 {
		return ""
	}
	return "--remote-debugging-port=" + strconv.Itoa(port)
}

// EnvironmentCompleted: the WebView2 environment is up; make the controller.
func (a *app) EnvironmentCompleted(code webviewloader.HRESULT, env *webviewloader.ICoreWebView2Environment) webviewloader.HRESULT {
	if code < 0 || env == nil {
		a.fail(fmt.Errorf("WebView2 environment: %w", syscall.Errno(uint32(code))))
		return 0
	}
	a.env = unsafe.Pointer(env)
	comAddRef(a.env) // the loader releases its reference after this call
	h := a.keep(newHandler(a.controllerCompleted))
	if err := hresult(comCall(a.env, envCreateController, uintptr(a.hwnd), uintptr(unsafe.Pointer(h)))); err != nil {
		a.fail(fmt.Errorf("WebView2 controller: %w", err))
	}
	return 0
}

// keep holds h for as long as the app runs: WebView2 has its address.
func (a *app) keep(h *comHandler) *comHandler {
	a.handlers = append(a.handlers, h)
	return h
}

// fail ends the app when WebView2 cannot start: runApp then falls back to a browser.
func (a *app) fail(err error) {
	a.logf("%v", err)
	a.runErr = errNoWebView
	a.destroy()
}

// controllerCompleted: set the web view up, then load the sign-in link when it is
// there.
func (a *app) controllerCompleted(code uintptr, ctl unsafe.Pointer) uintptr {
	if hresult(code) != nil || ctl == nil {
		a.fail(fmt.Errorf("WebView2 controller: %w", syscall.Errno(code)))
		return 0
	}
	comAddRef(ctl)
	a.controller = ctl
	wv, err := comGetPtr(ctl, ctlGetCoreWebView2)
	if err != nil || wv == nil {
		a.fail(fmt.Errorf("WebView2: %w", err))
		return 0
	}
	a.webview = wv // get_CoreWebView2 hands us a reference
	spellCheckMenu := a.enableSpellCheckContextMenu()
	a.configure(spellCheckMenu)

	for _, e := range []struct {
		slot int
		fn   func(uintptr, unsafe.Pointer) uintptr
	}{
		{wvAddNavigationStarting, a.navigationStarting},
		{wvAddNavigationCompleted, a.navigationCompleted},
		{wvAddPermissionRequested, a.permissionRequested},
		{wvAddNewWindowRequested, a.newWindowRequested},
		{wvAddWebMessageReceived, a.webMessageReceived},
		{wvAddProcessFailed, a.processFailed},
	} {
		if err := comAddHandler(wv, e.slot, a.keep(newHandler(e.fn))); err != nil {
			a.fail(fmt.Errorf("WebView2 setup: %w", err))
			return 0
		}
	}
	titleBar := map[string]any{"style": "overlay", "insetLeft": 0, "controls": "windows"}
	inject := desktop.InjectScriptWithOptions("windows", "webview2", version, desktop.HostOptions{
		TitleBar:       titleBar,
		SpellCheckMenu: spellCheckMenu,
	})
	if err := comPutString(wv, wvAddScriptOnDocumentCreated, inject, 0); err != nil {
		a.fail(fmt.Errorf("WebView2 setup: %w", err))
		return 0
	}
	a.resizeWebView()
	a.subclassWebViewChild()
	_ = comPutBool(ctl, ctlPutIsVisible, true)
	a.focusWebView()
	if a.pendingNav != "" {
		a.navigate(a.pendingNav)
	} else if a.link.Origin == "" {
		a.showPage("Starting Syre…", "")
	}
	return 0
}

// configure applies the app's settings: no status bar, no built-in context menus
// (except when spellCheckMenu filters ContextMenuRequested down to spelling fixes
// only), no dropping files or links onto the window (that would navigate it), no
// swipe navigation, and the user agent suffix. Developer tools only in dev builds.
func (a *app) configure(spellCheckMenu bool) {
	s, err := comGetPtr(a.webview, wvGetSettings)
	if err != nil || s == nil {
		a.logf("WebView2 settings: %v", err)
		return
	}
	defer comRelease(s)
	_ = comPutBool(s, setPutIsStatusBarEnabled, false)
	_ = comPutBool(s, setPutAreDevToolsEnabled, version == "dev")
	_ = comPutBool(s, setPutAreDefaultContextMenusEnabled, spellCheckMenu)
	if s2 := comQuery(s, iidSettings2); s2 != nil {
		defer comRelease(s2)
		ua, err := comGetString(s2, set2GetUserAgent)
		if err == nil && ua != "" && !strings.Contains(ua, "SyreDesktop/") {
			_ = comPutString(s2, set2PutUserAgent, ua+" SyreDesktop/"+version)
		}
	}
	if s6 := comQuery(s, iidSettings6); s6 != nil {
		defer comRelease(s6)
		_ = comPutBool(s6, set6PutIsSwipeNavigation, false)
	}
	if s9 := comQuery(s, iidSettings9); s9 != nil {
		defer comRelease(s9)
		_ = comPutBool(s9, set9PutIsNonClientRegionSupportEnabled, true)
	}
	if c4 := comQuery(a.controller, iidController4); c4 != nil {
		defer comRelease(c4)
		_ = comPutBool(c4, ctl4PutAllowExternalDrop, false)
	}
}

// enableSpellCheckContextMenu hooks ICoreWebView2_11::add_ContextMenuRequested so
// WebView2's native context menu is filtered down to spelling fixes only. If the
// runtime does not expose ICoreWebView2_11, returns false so built-in context menus
// remain disabled.
func (a *app) enableSpellCheckContextMenu() bool {
	wv11 := comQuery(a.webview, iidCoreWebView2_11)
	if wv11 == nil {
		return false
	}
	defer comRelease(wv11)
	if err := comAddHandler(wv11, wv11AddContextMenuRequested, a.keep(newHandler(a.contextMenuRequested))); err != nil {
		a.logf("WebView2 ContextMenuRequested: %v", err)
		return false
	}
	return true
}

// contextMenuRequested keeps only spelling-fix items from WebView2's native menu on
// editable targets. When no spelling items are present (or the target is not
// editable), suppresses the native menu completely and—for editable fields on the
// hub—asks the page to show Syre's custom HTML edit menu instead.
func (a *app) contextMenuRequested(_ uintptr, args unsafe.Pointer) uintptr {
	if !isWebView2TargetEditable(args) {
		_ = comPutBool(args, cmArgsPutHandled, true)
		return 0
	}
	items, err := comGetPtr(args, cmArgsGetMenuItems)
	if err != nil || items == nil {
		_ = comPutBool(args, cmArgsPutHandled, true)
		return 0
	}
	defer comRelease(items)

	count, err := comGetUint32(items, cmItemsGetCount)
	if err != nil {
		_ = comPutBool(args, cmArgsPutHandled, true)
		return 0
	}
	kinds := make([]desktop.MenuItemKind, count)
	for i := uint32(0); i < count; i++ {
		item, err := comGetPtrAt(items, cmItemsGetValueAtIndex, i)
		if err != nil || item == nil {
			continue
		}
		name, _ := comGetString(item, cmItemGetName)
		kind, _ := comGetInt32(item, cmItemGetKind)
		comRelease(item)
		kinds[i] = classifyWebView2MenuItem(name, kind)
	}

	removeDesc, kept := desktop.FilterSpellingMenuItems(kinds)
	if kept > 0 {
		for _, idx := range removeDesc {
			_ = comCallUint32(items, cmItemsRemoveValueAtIndex, uint32(idx))
		}
		return 0 // Handled stays false: WebView2 displays the spelling-only menu.
	}

	_ = comPutBool(args, cmArgsPutHandled, true)
	if a.loaded {
		a.post(func() { a.Eval(desktop.ContextMenuFallbackEvent()) })
	}
	return 0
}

func isWebView2TargetEditable(args unsafe.Pointer) bool {
	target, err := comGetPtr(args, cmArgsGetContextMenuTarget)
	if err != nil || target == nil {
		return false
	}
	defer comRelease(target)
	editable, err := comGetInt32(target, cmTargetGetIsEditable)
	return err == nil && editable != 0
}

func classifyWebView2MenuItem(name string, kind int32) desktop.MenuItemKind {
	if kind == cmItemKindSeparator {
		return desktop.MenuItemSeparator
	}
	if strings.EqualFold(name, "spellCheck") {
		return desktop.MenuItemSpelling
	}
	return desktop.MenuItemOther
}

func (a *app) resizeWebView() {
	if a.controller != nil {
		_ = comPutBounds(a.controller, clientRect(a.hwnd))
	}
}

func (a *app) focusWebView() {
	if a.controller != nil {
		comCall(a.controller, ctlMoveFocus, moveFocusProgrammatic)
	}
}

func (a *app) windowMoved() {
	if a.controller != nil {
		comCall(a.controller, ctlNotifyParentPositionChanged)
	}
}

func (a *app) closeWebView() {
	if a.controller != nil {
		comCall(a.controller, ctlClose)
		a.controller, a.webview = nil, nil
	}
}

// navigate loads url in the window, once the web view is up.
func (a *app) navigate(url string) {
	if a.webview == nil {
		a.pendingNav = url
		return
	}
	a.pendingNav = ""
	if err := comPutString(a.webview, wvNavigate, url); err != nil {
		a.logf("navigate: %v", err)
	}
}

// showPage shows a page of the app's own: while it signs in, or why it could not
// (detail), with a button that signs in again.
func (a *app) showPage(title, detail string) {
	if a.webview == nil {
		return
	}
	var b bytes.Buffer
	b.WriteString(`<!doctype html><meta charset="utf-8"><title>Syre</title><style>` +
		`body{font:15px system-ui,sans-serif;margin:0;display:grid;place-items:center;height:100vh;` +
		`background:#fff;color:#222}@media(prefers-color-scheme:dark){body{background:#1b1b1f;color:#ddd}}` +
		`main{max-width:36em;padding:2em;text-align:center}p{opacity:.8;white-space:pre-wrap}` +
		`a{display:inline-block;margin-top:1em;padding:.5em 1.2em;border-radius:6px;background:#3b6fd8;color:#fff;text-decoration:none}` +
		`</style><main><h2>`)
	b.WriteString(html.EscapeString(title))
	b.WriteString("</h2>")
	if detail != "" {
		b.WriteString("<p>" + html.EscapeString(detail) + "</p><a href=\"syre://open\">Try again</a>")
	}
	b.WriteString("</main>")
	// A data: URL: Decide ignores data:, so the app lets this one navigation through.
	a.allowData = true
	a.navigate("data:text/html;base64," + base64.StdEncoding.EncodeToString(b.Bytes()))
}

// signIn gets a fresh sign-in link (`syre open --json`, in this process: it starts the
// hub and syred when needed) and loads it. It runs off the UI thread.
func (a *app) signIn() {
	link, err := appSignIn(a.ctx)
	a.post(func() {
		if err != nil {
			a.logf("sign in: %v", err)
			a.showPage("Syre did not start", err.Error())
			return
		}
		a.logf("signing in at %s", link.Origin)
		a.link = link
		a.loaded = false
		a.navigate(link.URL)
	})
}

// navigationStarting polices every main-frame navigation (desktop.Decide).
func (a *app) navigationStarting(_ uintptr, args unsafe.Pointer) uintptr {
	uri, err := comGetString(args, navStartGetURI)
	if err != nil {
		_ = comPutBool(args, navStartPutCancel, true)
		return 0
	}
	if strings.HasPrefix(uri, "data:") && a.allowData {
		a.allowData = false
		return 0
	}
	action := desktop.Decide(a.link.Origin, uri)
	if action != desktop.Stay {
		_ = comPutBool(args, navStartPutCancel, true)
	}
	a.act(action, uri, false)
	return 0
}

// newWindowRequested: target=_blank, window.open and the context menu's "Open link in
// new window" go through the same policy; a link on the hub opens in this window.
func (a *app) newWindowRequested(_ uintptr, args unsafe.Pointer) uintptr {
	_ = comPutBool(args, newWinPutHandled, true) // never a second WebView2 window
	uri, err := comGetString(args, newWinGetURI)
	if err != nil {
		return 0
	}
	a.act(desktop.Decide(a.link.Origin, uri), uri, true)
	return 0
}

// permissionRequested pre-allows microphone access for the hub's own origin so
// speech-to-text dictation works without popping up an Edge permission dialog.
func (a *app) permissionRequested(_ uintptr, args unsafe.Pointer) uintptr {
	uri, err := comGetString(args, permGetURI)
	if err != nil {
		return 0
	}
	kind, err := comGetInt32(args, permGetKind)
	if err != nil {
		return 0
	}
	if shouldAllowWebViewPermission(a.link.Origin, uri, kind) {
		_ = hresult(comCall(args, permPutState, permStateAllow))
	}
	return 0
}

func shouldAllowWebViewPermission(hubOrigin, uri string, kind int32) bool {
	return kind == permKindMicrophone &&
		hubOrigin != "" &&
		desktop.OriginOf(uri) != "" &&
		desktop.Decide(hubOrigin, uri) == desktop.Stay
}

// act does what the policy said for uri (the navigation is already cancelled unless
// it stays).
func (a *app) act(action desktop.Action, uri string, newWindow bool) {
	switch action {
	case desktop.Stay:
		// A new window on the hub loads here; a blank one (window.open()) would only
		// blank the app.
		if newWindow && desktop.OriginOf(uri) != "" {
			a.navigate(uri)
		}
	case desktop.External:
		a.logf("opening %s outside the app", redactURL(uri))
		a.openOutside(uri)
	case desktop.Launcher:
		a.showPage("Signing in…", "")
		go a.signIn()
	case desktop.Ignore:
		a.logf("ignored a navigation to %s", redactURL(uri))
	}
}

func (a *app) openOutside(uri string) {
	go func() {
		if err := desktop.OpenDefault(uri); err != nil {
			a.logf("open %s: %v", redactURL(uri), err)
		}
	}()
}

// redactURL keeps a URL's scheme, host and path for the log (a sign-in code or a
// token in a query or fragment stays out of it).
func redactURL(u string) string {
	if strings.HasPrefix(u, "data:") {
		return "data:…"
	}
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		u = u[:i]
	}
	if strings.Contains(u, "/pair/") {
		u = u[:strings.Index(u, "/pair/")] + "/pair/…"
	}
	return textutil.EllipsizeBytes(u, 200)

}

// navigationCompleted: a hub page is up; a toast click that started the app opens
// its page now.
func (a *app) navigationCompleted(_ uintptr, args unsafe.Pointer) uintptr {
	ok, _ := comGetInt32(args, navDoneGetIsSuccess)
	src, err := comGetString(a.webview, wvGetSource)
	if ok == 0 || err != nil || desktop.OriginOf(src) == "" || desktop.Decide(a.link.Origin, src) != desktop.Stay {
		return 0
	}
	a.loaded = true
	a.Eval(winapp.WindowStateEvent(isZoomed(a.hwnd)))
	if a.pendingURL != "" {
		url := a.pendingURL
		a.pendingURL = ""
		// The page's own scripts (its HostService listener) start after load.
		go func() {
			time.Sleep(1500 * time.Millisecond)
			a.post(func() { a.openInPage(url) })
		}()
	}
	return 0
}

// processFailed: the page's renderer crashed or hung, reload it; the browser process
// went away, start the web view again.
func (a *app) processFailed(_ uintptr, args unsafe.Pointer) uintptr {
	kind, _ := comGetInt32(args, failGetKind)
	a.logf("WebView2 process failed (kind %d)", kind)
	switch kind {
	case failBrowserExited:
		a.closeWebView()
		a.env, a.loaded = nil, false
		if err := a.createWebView(); err != nil {
			a.fail(fmt.Errorf("WebView2 restart: %w", err))
			return 0
		}
		go a.signIn()
	case failRenderExited, failRenderUnresponsive:
		comCall(a.webview, wvReload)
	}
	return 0
}

// webMessageReceived: one JSON message from the page (desktop.ParseMessage), only
// from the hub's origin.
func (a *app) webMessageReceived(_ uintptr, args unsafe.Pointer) uintptr {
	src, err := comGetString(args, msgGetSource)
	if err != nil {
		return 0
	}
	raw, err := comGetString(args, msgTryGetString)
	if err != nil {
		a.logf("page message from %s is not a string", redactURL(src))
		return 0
	}
	if err := winapp.HandleMessage(a.link.Origin, src, raw, a); err != nil {
		a.logf("page message: %v", err)
	}
	return 0
}

// Eval runs script in the page (winapp.Host).
func (a *app) Eval(script string) {
	if a.webview == nil || script == "" {
		return
	}
	if err := comPutString(a.webview, wvExecuteScript, script, 0); err != nil {
		a.logf("eval: %v", err)
	}
}

// OpenExternal opens url with the default handler (winapp.Host).
func (a *app) OpenExternal(url string) error {
	a.logf("opening %s outside the app (asked by the page)", redactURL(url))
	a.openOutside(url)
	return nil
}

// HardReload clears WebView2's HTTP cache via CDP and reloads bypassing cache (winapp.ReloadHost).
func (a *app) HardReload() {
	if a.webview == nil {
		return
	}
	a.logf("hard reloading page (clearing WebView2 cache)")
	_ = comCallDevTools(a.webview, "Network.clearBrowserCache", "{}")
	if err := comCallDevTools(a.webview, "Page.reload", `{"ignoreCache":true}`); err != nil {
		a.logf("CDP Page.reload: %v; falling back to Reload", err)
		comCall(a.webview, wvReload)
	}
}

// openInPage brings the window forward for a toast click and tells the page which
// notification it was.
func (a *app) openInPage(url string) {
	a.showWindowFront()
	if url == "" {
		return
	}
	script, ok := winapp.OpenEvent(url)
	if !ok {
		a.logf("toast click with arguments %q ignored", redactURL(url))
		return
	}
	if !a.loaded {
		a.logf("toast click for %s: once the page is up", redactURL(url))
		a.pendingURL = url
		return
	}
	a.logf("toast click for %s", redactURL(url))
	a.Eval(script)
}
