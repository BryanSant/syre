package main

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// The few Win32 calls the desktop app's window needs (x/sys/windows has no user32).

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	ole32    = windows.NewLazySystemDLL("ole32.dll")
	dwmapi   = windows.NewLazySystemDLL("dwmapi.dll")
	comctl32 = windows.NewLazySystemDLL("comctl32.dll")

	procRegisterClassExW              = user32.NewProc("RegisterClassExW")
	procCreateWindowExW               = user32.NewProc("CreateWindowExW")
	procDefWindowProcW                = user32.NewProc("DefWindowProcW")
	procDestroyWindow                 = user32.NewProc("DestroyWindow")
	procGetMessageW                   = user32.NewProc("GetMessageW")
	procTranslateMessage              = user32.NewProc("TranslateMessage")
	procDispatchMessageW              = user32.NewProc("DispatchMessageW")
	procPostMessageW                  = user32.NewProc("PostMessageW")
	procSendMessageW                  = user32.NewProc("SendMessageW")
	procPostQuitMessage               = user32.NewProc("PostQuitMessage")
	procShowWindow                    = user32.NewProc("ShowWindow")
	procIsIconic                      = user32.NewProc("IsIconic")
	procIsZoomed                      = user32.NewProc("IsZoomed")
	procSetForegroundWindow           = user32.NewProc("SetForegroundWindow")
	procAllowSetForegroundWindow      = user32.NewProc("AllowSetForegroundWindow")
	procFindWindowW                   = user32.NewProc("FindWindowW")
	procFindWindowExW                 = user32.NewProc("FindWindowExW")
	procGetWindowThreadProcessId      = user32.NewProc("GetWindowThreadProcessId")
	procGetClientRect                 = user32.NewProc("GetClientRect")
	procGetWindowRect                 = user32.NewProc("GetWindowRect")
	procScreenToClient                = user32.NewProc("ScreenToClient")
	procGetWindowPlacement            = user32.NewProc("GetWindowPlacement")
	procSetWindowPlacement            = user32.NewProc("SetWindowPlacement")
	procSetWindowPos                  = user32.NewProc("SetWindowPos")
	procReleaseCapture                = user32.NewProc("ReleaseCapture")
	procLoadImageW                    = user32.NewProc("LoadImageW")
	procLoadCursorW                   = user32.NewProc("LoadCursorW")
	procGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	procGetSystemMetricsForDpi        = user32.NewProc("GetSystemMetricsForDpi")
	procGetDpiForWindow               = user32.NewProc("GetDpiForWindow")
	procMonitorFromRect               = user32.NewProc("MonitorFromRect")
	procMonitorFromWindow             = user32.NewProc("MonitorFromWindow")
	procGetMonitorInfoW               = user32.NewProc("GetMonitorInfoW")
	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procSetCurrentProcessAppID        = shell32.NewProc("SetCurrentProcessExplicitAppUserModelID")
	procGetModuleHandleW              = kernel32.NewProc("GetModuleHandleW")
	procGetConsoleWindow              = kernel32.NewProc("GetConsoleWindow")
	procAllocConsoleWithOptions       = kernel32.NewProc("AllocConsoleWithOptions")
	procCoRegisterClassObject         = ole32.NewProc("CoRegisterClassObject")
	procDwmExtendFrameIntoClientArea  = dwmapi.NewProc("DwmExtendFrameIntoClientArea")
	procSetWindowSubclass             = comctl32.NewProc("SetWindowSubclass")
	procDefSubclassProc               = comctl32.NewProc("DefSubclassProc")
)

const (
	wmDestroy       = 0x0002
	wmMove          = 0x0003
	wmSize          = 0x0005
	wmActivate      = 0x0006
	wmClose         = 0x0010
	wmQueryEndSess  = 0x0011
	wmEndSession    = 0x0016
	wmGetMinMaxInfo = 0x0024
	wmContextMenu   = 0x007B
	wmNcCalcSize    = 0x0083
	wmNcHitTest     = 0x0084
	wmNcLButtonDown = 0x00A1
	wmNcLButtonUp   = 0x00A2
	wmCommand       = 0x0111
	wmLButtonUp     = 0x0202
	wmRButtonUp     = 0x0205
	wmDpiChanged    = 0x02E0
	wmNull          = 0x0000
	wmApp           = 0x8000

	wmRun  = wmApp + 2 // run the queued funcs on the UI thread
	wmShow = wmApp + 3 // a second `syre app`: show the window

	wsOverlappedWindow = 0x00CF0000
	cwUseDefault       = ^uintptr(0x7FFFFFFF) // CW_USEDEFAULT (int 0x80000000)

	swHide          = 0
	swShowNormal    = 1
	swShowMaximized = 3
	swShow          = 5
	swMinimize      = 6
	swRestore       = 9
	swShowDefault   = 10

	sizeRestored  = 0
	sizeMinimized = 1
	sizeMaximized = 2

	htTransparent = ^uintptr(0) // -1
	htClient      = 1
	htCaption     = 2
	htMaxButton   = 9
	htLeft        = 10
	htRight       = 11
	htTop         = 12
	htTopLeft     = 13
	htTopRight    = 14
	htBottom      = 15
	htBottomLeft  = 16
	htBottomRight = 17

	imageIcon        = 1
	lrLoadFromFile   = 0x0010
	smCxIcon         = 11
	smCyIcon         = 12
	smCxSizeFrame    = 32
	smCxSmIcon       = 49
	smCySmIcon       = 50
	smCxPaddedBorder = 92

	idcArrow = 32512

	swpNoSize       = 0x0001
	swpNoMove       = 0x0002
	swpNoZOrder     = 0x0004
	swpNoActivate   = 0x0010
	swpFrameChanged = 0x0020

	monitorDefaultToNull    = 0
	monitorDefaultToNearest = 2

	coinitApartmentThreaded = 0x2
	clsctxLocalServer       = 0x4
	regclsMultipleUse       = 1
)

// dpiAwarenessPerMonitorV2 is DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2.
const dpiAwarenessPerMonitorV2 = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4

type point struct{ X, Y int32 }

type rect struct{ Left, Top, Right, Bottom int32 }

type msg struct {
	Hwnd    windows.HWND
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      point
	private uint32
}

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   windows.Handle
	Icon       windows.Handle
	Cursor     windows.Handle
	Background windows.Handle
	MenuName   *uint16
	ClassName  *uint16
	IconSm     windows.Handle
}

type windowPlacement struct {
	Length         uint32
	Flags          uint32
	ShowCmd        uint32
	MinPosition    point
	MaxPosition    point
	NormalPosition rect
}

type minMaxInfo struct {
	Reserved, MaxSize, MaxPosition, MinTrackSize, MaxTrackSize point
}

type margins struct {
	Left, Right, Top, Bottom int32
}

type ncCalcSizeParams struct {
	Rgrc  [3]rect
	Lppos uintptr
}

type monitorInfo struct {
	Size    uint32
	Monitor rect
	Work    rect
	Flags   uint32
}

// notifyIconData is NOTIFYICONDATAW (Vista and later).

func utf16(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(s)
	return p
}

func loWord(v uintptr) uint32 { return uint32(v & 0xFFFF) }

func showWindow(h windows.HWND, cmd int) { procShowWindow.Call(uintptr(h), uintptr(cmd)) }

func postMessage(h windows.HWND, m uint32, w, l uintptr) {
	procPostMessageW.Call(uintptr(h), uintptr(m), w, l)
}

func clientRect(h windows.HWND) rect {
	var r rect
	procGetClientRect.Call(uintptr(h), uintptr(unsafe.Pointer(&r)))
	return r
}

func placement(h windows.HWND) (windowPlacement, bool) {
	wp := windowPlacement{Length: uint32(unsafe.Sizeof(windowPlacement{}))}
	ok, _, _ := procGetWindowPlacement.Call(uintptr(h), uintptr(unsafe.Pointer(&wp)))
	return wp, ok != 0
}

func loadIcon(path string, cx, cy int) windows.Handle {
	h, _, _ := procLoadImageW.Call(0, uintptr(unsafe.Pointer(utf16(path))), imageIcon, uintptr(cx), uintptr(cy), lrLoadFromFile)
	return windows.Handle(h)
}

func systemMetric(i int) int {
	v, _, _ := procGetSystemMetrics.Call(uintptr(i))
	return int(int32(v))
}

// findWindow finds a top-level window (hidden ones too) by class.
func findWindow(class string) windows.HWND {
	h, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(utf16(class))), 0)
	return windows.HWND(h)
}

func findChildWindow(parent windows.HWND, class string) windows.HWND {
	h, _, _ := procFindWindowExW.Call(uintptr(parent), 0, uintptr(unsafe.Pointer(utf16(class))), 0)
	return windows.HWND(h)
}

func isZoomed(h windows.HWND) bool {
	r, _, _ := procIsZoomed.Call(uintptr(h))
	return r != 0
}

func getDpi(h windows.HWND) uint32 {
	if procGetDpiForWindow.Find() == nil {
		if d, _, _ := procGetDpiForWindow.Call(uintptr(h)); d != 0 {
			return uint32(d)
		}
	}
	return 96
}

func frameBorderPx(h windows.HWND) int32 {
	dpi := getDpi(h)
	if procGetSystemMetricsForDpi.Find() == nil {
		f, _, _ := procGetSystemMetricsForDpi.Call(smCxSizeFrame, uintptr(dpi))
		p, _, _ := procGetSystemMetricsForDpi.Call(smCxPaddedBorder, uintptr(dpi))
		if b := int32(f) + int32(p); b > 0 {
			return b
		}
	}
	return int32(8 * dpi / 96)
}

func extendFrame(h windows.HWND) {
	if procDwmExtendFrameIntoClientArea.Find() == nil {
		m := margins{Top: 1}
		procDwmExtendFrameIntoClientArea.Call(uintptr(h), uintptr(unsafe.Pointer(&m)))
	}
}

func monitorWorkArea(h windows.HWND) (rect, bool) {
	m, _, _ := procMonitorFromWindow.Call(uintptr(h), monitorDefaultToNearest)
	if m == 0 {
		return rect{}, false
	}
	mi := monitorInfo{Size: uint32(unsafe.Sizeof(monitorInfo{}))}
	ok, _, _ := procGetMonitorInfoW.Call(m, uintptr(unsafe.Pointer(&mi)))
	return mi.Work, ok != 0
}
