package main

import (
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Just enough of WebView2's COM interfaces for the desktop app, called through their
// vtables (WebView2.idl gives the order). github.com/wailsapp/go-webview2's generated
// bindings cannot be linked in: their package init panics (a callback takes a struct
// by value), their string getters pass the wrong pointer, and their derived interfaces
// have the wrong vtable layout. Its pure-Go loader (webviewloader) is fine and used.

// Vtable slots. Each interface extends the one before it, so slots keep counting.
const (
	// IUnknown
	slotQueryInterface = 0
	slotAddRef         = 1
	slotRelease        = 2

	// ICoreWebView2Environment
	envCreateController = 3

	// ICoreWebView2Controller (… Controller4)
	ctlPutIsVisible                        = 4
	ctlPutBounds                           = 6
	ctlMoveFocus                           = 12
	ctlNotifyParentPositionChanged         = 23
	ctlClose                               = 24
	ctlGetCoreWebView2                     = 25
	ctl4PutAllowExternalDrop               = 37
	iidController4                         = "{97d418d5-a426-4e49-a151-e1a10f327d9e}"
	moveFocusProgrammatic          uintptr = 0

	// ICoreWebView2
	wvGetSettings                = 3
	wvGetSource                  = 4
	wvNavigate                   = 5
	wvAddNavigationStarting      = 7
	wvAddNavigationCompleted     = 15
	wvAddPermissionRequested     = 23
	wvAddProcessFailed           = 25
	wvAddScriptOnDocumentCreated = 27
	wvExecuteScript              = 29
	wvReload                     = 31
	wvAddWebMessageReceived      = 34
	wvCallDevToolsProtocolMethod = 36
	wvAddNewWindowRequested      = 44

	// ICoreWebView2_11 (inherits ICoreWebView2 through ICoreWebView2_10)
	wv11AddContextMenuRequested = 100
	iidCoreWebView2_11          = "{0be78e56-c193-4051-b943-23b460c08bdb}"

	// ICoreWebView2ContextMenuRequestedEventArgs / ItemCollection / Item / Target
	cmArgsGetMenuItems               = 3
	cmArgsGetContextMenuTarget       = 4
	cmArgsPutHandled                 = 8
	cmItemsGetCount                  = 3
	cmItemsGetValueAtIndex           = 4
	cmItemsRemoveValueAtIndex        = 5
	cmItemGetName                    = 3
	cmItemGetKind                    = 8
	cmTargetGetIsEditable            = 4
	cmItemKindSeparator        int32 = 3

	// ICoreWebView2Settings (… Settings9)
	setPutIsStatusBarEnabled               = 10
	setPutAreDevToolsEnabled               = 12
	setPutAreDefaultContextMenusEnabled    = 14
	set2GetUserAgent                       = 21
	set2PutUserAgent                       = 22
	set6PutIsSwipeNavigation               = 32
	set9PutIsNonClientRegionSupportEnabled = 38
	iidSettings2                           = "{ee9a0f68-f46c-4e32-ac23-ef8cac224d2a}"
	iidSettings6                           = "{11cb3acd-9bc8-43b8-83bf-f40753714f87}"
	iidSettings9                           = "{0528a73b-e92d-49f4-927a-e547dddaa37d}"

	// Event args
	navStartGetURI      = 3
	navStartPutCancel   = 8
	newWinGetURI        = 3
	newWinPutHandled    = 6
	msgGetSource        = 3
	msgTryGetString     = 5
	navDoneGetIsSuccess = 3
	permGetURI          = 3
	permGetKind         = 4
	permPutState        = 7
	failGetKind         = 3
)

// WebView2 permission kinds and states (COREWEBVIEW2_PERMISSION_KIND / STATE).
const (
	permKindMicrophone int32   = 1
	permStateAllow     uintptr = 1
)

// Process failure kinds (COREWEBVIEW2_PROCESS_FAILED_KIND).
const (
	failBrowserExited      = 0
	failRenderExited       = 1
	failRenderUnresponsive = 2
)

// comCall calls slot of the COM object obj.
func comCall(obj unsafe.Pointer, slot int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, slot*int(unsafe.Sizeof(uintptr(0)))))
	r, _, _ := syscall.SyscallN(fn, append([]uintptr{uintptr(obj)}, args...)...)
	return r
}

func hresult(r uintptr) error {
	if int32(r) < 0 {
		return syscall.Errno(r)
	}
	return nil
}

// comCallDevTools invokes ICoreWebView2::CallDevToolsProtocolMethod(method, params, nil).
func comCallDevTools(wv unsafe.Pointer, method, params string) error {
	m, err := windows.UTF16PtrFromString(method)
	if err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(params)
	if err != nil {
		return err
	}
	return hresult(comCall(wv, wvCallDevToolsProtocolMethod, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(p)), 0))
}

func comAddRef(obj unsafe.Pointer) { comCall(obj, slotAddRef) }

func comRelease(obj unsafe.Pointer) {
	if obj != nil {
		comCall(obj, slotRelease)
	}
}

// comQuery asks obj for another of its interfaces (nil: it has none; older runtimes
// lack the newer settings).
func comQuery(obj unsafe.Pointer, iid string) unsafe.Pointer {
	g, err := windows.GUIDFromString(iid)
	if err != nil {
		return nil
	}
	var out unsafe.Pointer
	if hresult(comCall(obj, slotQueryInterface, uintptr(unsafe.Pointer(&g)), uintptr(unsafe.Pointer(&out)))) != nil {
		return nil
	}
	return out
}

// comGetString calls a getter with an LPWSTR* out-parameter (freed with CoTaskMemFree).
func comGetString(obj unsafe.Pointer, slot int) (string, error) {
	var p *uint16
	if err := hresult(comCall(obj, slot, uintptr(unsafe.Pointer(&p)))); err != nil {
		return "", err
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(p))
	return windows.UTF16PtrToString(p), nil
}

// comGetPtr calls a getter with an out-parameter of a pointer or a 32-bit value.
func comGetPtr(obj unsafe.Pointer, slot int) (unsafe.Pointer, error) {
	var p unsafe.Pointer
	err := hresult(comCall(obj, slot, uintptr(unsafe.Pointer(&p))))
	return p, err
}

func comGetInt32(obj unsafe.Pointer, slot int) (int32, error) {
	var v int32
	err := hresult(comCall(obj, slot, uintptr(unsafe.Pointer(&v))))
	return v, err
}

func comGetUint32(obj unsafe.Pointer, slot int) (uint32, error) {
	var v uint32
	err := hresult(comCall(obj, slot, uintptr(unsafe.Pointer(&v))))
	return v, err
}

func comGetPtrAt(obj unsafe.Pointer, slot int, index uint32) (unsafe.Pointer, error) {
	var p unsafe.Pointer
	err := hresult(comCall(obj, slot, uintptr(index), uintptr(unsafe.Pointer(&p))))
	return p, err
}

func comCallUint32(obj unsafe.Pointer, slot int, value uint32) error {
	return hresult(comCall(obj, slot, uintptr(value)))
}

func comPutString(obj unsafe.Pointer, slot int, s string, extra ...uintptr) error {
	p, err := windows.UTF16PtrFromString(s)
	if err != nil {
		return err
	}
	return hresult(comCall(obj, slot, append([]uintptr{uintptr(unsafe.Pointer(p))}, extra...)...))
}

func comPutBool(obj unsafe.Pointer, slot int, v bool) error {
	var b uintptr
	if v {
		b = 1
	}
	return hresult(comCall(obj, slot, b))
}

// comPutBounds is ICoreWebView2Controller::put_Bounds(RECT): a 16-byte struct by value,
// which x64 passes by reference and arm64 in two registers.
func comPutBounds(ctl unsafe.Pointer, r rect) error {
	switch runtime.GOARCH {
	case "arm64":
		w := *(*[2]uintptr)(unsafe.Pointer(&r))
		return hresult(comCall(ctl, ctlPutBounds, w[0], w[1]))
	case "386":
		return hresult(comCall(ctl, ctlPutBounds, uintptr(r.Left), uintptr(r.Top), uintptr(r.Right), uintptr(r.Bottom)))
	}
	return hresult(comCall(ctl, ctlPutBounds, uintptr(unsafe.Pointer(&r))))
}

// comAddHandler registers h for an add_X event (the token is not kept: the app never
// removes a handler).
func comAddHandler(obj unsafe.Pointer, slot int, h *comHandler) error {
	var token int64
	return hresult(comCall(obj, slot, uintptr(unsafe.Pointer(h)), uintptr(unsafe.Pointer(&token))))
}

// comHandler is a COM event or completion handler implemented in Go: every WebView2
// handler interface is IUnknown plus Invoke(this, a, b). The app keeps each one
// referenced for as long as WebView2 may call it (Go does not move heap objects).
type comHandler struct {
	vtbl *[4]uintptr
	fn   func(a uintptr, b unsafe.Pointer) uintptr // a: the sender, or a completion's HRESULT
}

var comHandlerVtbl = [4]uintptr{
	windows.NewCallback(func(this *comHandler, _ unsafe.Pointer, out *unsafe.Pointer) uintptr {
		*out = unsafe.Pointer(this) // one interface (and IUnknown): itself
		return 0
	}),
	windows.NewCallback(func(*comHandler) uintptr { return 1 }),
	windows.NewCallback(func(*comHandler) uintptr { return 1 }),
	windows.NewCallback(func(this *comHandler, a uintptr, b unsafe.Pointer) uintptr { return this.fn(a, b) }),
}

func newHandler(fn func(a uintptr, b unsafe.Pointer) uintptr) *comHandler {
	return &comHandler{vtbl: &comHandlerVtbl, fn: fn}
}
