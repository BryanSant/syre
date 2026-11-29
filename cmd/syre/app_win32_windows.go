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

	procRegisterClassExW              = user32.NewProc("RegisterClassExW")
	procCreateWindowExW               = user32.NewProc("CreateWindowExW")
	procDefWindowProcW                = user32.NewProc("DefWindowProcW")
	procDestroyWindow                 = user32.NewProc("DestroyWindow")
	procGetMessageW                   = user32.NewProc("GetMessageW")
	procTranslateMessage              = user32.NewProc("TranslateMessage")
	procDispatchMessageW              = user32.NewProc("DispatchMessageW")
	procPostMessageW                  = user32.NewProc("PostMessageW")
	procPostQuitMessage               = user32.NewProc("PostQuitMessage")
	procShowWindow                    = user32.NewProc("ShowWindow")
	procIsIconic                      = user32.NewProc("IsIconic")
	procSetForegroundWindow           = user32.NewProc("SetForegroundWindow")
	procAllowSetForegroundWindow      = user32.NewProc("AllowSetForegroundWindow")
	procFindWindowW                   = user32.NewProc("FindWindowW")
	procGetWindowThreadProcessId      = user32.NewProc("GetWindowThreadProcessId")
	procGetClientRect                 = user32.NewProc("GetClientRect")
	procGetWindowPlacement            = user32.NewProc("GetWindowPlacement")
	procSetWindowPlacement            = user32.NewProc("SetWindowPlacement")
	procSetWindowPos                  = user32.NewProc("SetWindowPos")
	procLoadImageW                    = user32.NewProc("LoadImageW")
	procLoadCursorW                   = user32.NewProc("LoadCursorW")
	procGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	procCreatePopupMenu               = user32.NewProc("CreatePopupMenu")
	procAppendMenuW                   = user32.NewProc("AppendMenuW")
	procTrackPopupMenu                = user32.NewProc("TrackPopupMenu")
	procDestroyMenu                   = user32.NewProc("DestroyMenu")
	procSetMenuDefaultItem            = user32.NewProc("SetMenuDefaultItem")
	procGetCursorPos                  = user32.NewProc("GetCursorPos")
	procRegisterWindowMessageW        = user32.NewProc("RegisterWindowMessageW")
	procMonitorFromRect               = user32.NewProc("MonitorFromRect")
	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procShellNotifyIconW              = shell32.NewProc("Shell_NotifyIconW")
	procSetCurrentProcessAppID        = shell32.NewProc("SetCurrentProcessExplicitAppUserModelID")
	procGetModuleHandleW              = kernel32.NewProc("GetModuleHandleW")
	procGetConsoleWindow              = kernel32.NewProc("GetConsoleWindow")
	procAllocConsoleWithOptions       = kernel32.NewProc("AllocConsoleWithOptions")
	procCoRegisterClassObject         = ole32.NewProc("CoRegisterClassObject")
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
	wmCommand       = 0x0111
	wmLButtonUp     = 0x0202
	wmRButtonUp     = 0x0205
	wmDpiChanged    = 0x02E0
	wmNull          = 0x0000
	wmApp           = 0x8000

	wmTray = wmApp + 1 // the tray icon's callback
	wmRun  = wmApp + 2 // run the queued funcs on the UI thread
	wmShow = wmApp + 3 // a second `syre app`: show the window

	ninSelect    = 0x0400 // WM_USER
	ninKeySelect = ninSelect | 1

	wsOverlappedWindow = 0x00CF0000
	cwUseDefault       = ^uintptr(0x7FFFFFFF) // CW_USEDEFAULT (int 0x80000000)

	swHide          = 0
	swShowNormal    = 1
	swShowMaximized = 3
	swShow          = 5
	swRestore       = 9
	swShowDefault   = 10

	sizeMinimized = 1

	imageIcon      = 1
	lrLoadFromFile = 0x0010
	smCxIcon       = 11
	smCyIcon       = 12
	smCxSmIcon     = 49
	smCySmIcon     = 50

	idcArrow = 32512

	mfString    = 0x0000
	mfSeparator = 0x0800

	tpmRightButton = 0x0002
	tpmBottomAlign = 0x0020
	tpmReturnCmd   = 0x0100

	nimAdd        = 0
	nimModify     = 1
	nimDelete     = 2
	nimSetVersion = 4
	nifMessage    = 0x01
	nifIcon       = 0x02
	nifTip        = 0x04
	nifShowTip    = 0x80
	nifGUID       = 0x20

	notifyIconVersion4 = 4

	swpNoZOrder   = 0x0004
	swpNoActivate = 0x0010

	monitorDefaultToNull = 0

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

// notifyIconData is NOTIFYICONDATAW (Vista and later).
type notifyIconData struct {
	Size            uint32
	Wnd             windows.HWND
	ID              uint32
	Flags           uint32
	CallbackMessage uint32
	Icon            windows.Handle
	Tip             [128]uint16
	State           uint32
	StateMask       uint32
	Info            [256]uint16
	Version         uint32
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GUIDItem        windows.GUID
	BalloonIcon     windows.Handle
}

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
