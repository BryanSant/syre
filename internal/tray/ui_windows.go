package tray

import (
	"context"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"time"
	"unsafe"

	"github.com/BryanSant/syre/internal/winapp"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// The Windows shell (SYR-VSAQ6): a notification-area icon on a message-only window, pure
// Go. Left click opens Syre (a hub machine); right click shows the menu, refreshed just
// before it opens. The icon is the crown in white on a dark taskbar and black on a light
// one, and follows the theme (WM_SETTINGCHANGE).

var (
	user32  = windows.NewLazySystemDLL("user32.dll")
	shell32 = windows.NewLazySystemDLL("shell32.dll")
	gdi32   = windows.NewLazySystemDLL("gdi32.dll")

	procRegisterClassExW       = user32.NewProc("RegisterClassExW")
	procCreateWindowExW        = user32.NewProc("CreateWindowExW")
	procDefWindowProcW         = user32.NewProc("DefWindowProcW")
	procDestroyWindow          = user32.NewProc("DestroyWindow")
	procGetMessageW            = user32.NewProc("GetMessageW")
	procTranslateMessage       = user32.NewProc("TranslateMessage")
	procDispatchMessageW       = user32.NewProc("DispatchMessageW")
	procPostMessageW           = user32.NewProc("PostMessageW")
	procPostQuitMessage        = user32.NewProc("PostQuitMessage")
	procSetForegroundWindow    = user32.NewProc("SetForegroundWindow")
	procLoadImageW             = user32.NewProc("LoadImageW")
	procDestroyIcon            = user32.NewProc("DestroyIcon")
	procGetSystemMetrics       = user32.NewProc("GetSystemMetrics")
	procCreatePopupMenu        = user32.NewProc("CreatePopupMenu")
	procAppendMenuW            = user32.NewProc("AppendMenuW")
	procInsertMenuItemW        = user32.NewProc("InsertMenuItemW")
	procTrackPopupMenu         = user32.NewProc("TrackPopupMenu")
	procDestroyMenu            = user32.NewProc("DestroyMenu")
	procSetMenuDefaultItem     = user32.NewProc("SetMenuDefaultItem")
	procGetCursorPos           = user32.NewProc("GetCursorPos")
	procRegisterWindowMessageW = user32.NewProc("RegisterWindowMessageW")
	procMessageBoxW            = user32.NewProc("MessageBoxW")
	procFindWindowW            = user32.NewProc("FindWindowW")
	procShellNotifyIconW       = shell32.NewProc("Shell_NotifyIconW")
	procCreateDIBSection       = gdi32.NewProc("CreateDIBSection")
	procDeleteObject           = gdi32.NewProc("DeleteObject")
)

const (
	wmDestroy       = 0x0002
	wmSettingChange = 0x001A
	wmContextMenu   = 0x007B
	wmCommand       = 0x0111
	wmLButtonUp     = 0x0202
	wmRButtonUp     = 0x0205
	wmNull          = 0x0000
	wmApp           = 0x8000
	wmTray          = wmApp + 1
	wmStop          = wmApp + 2
	wmTip           = wmApp + 3

	ninSelect    = 0x0400
	ninKeySelect = ninSelect | 1

	hwndMessage = ^uintptr(2) // (HWND)-3

	imageIcon      = 1
	lrLoadFromFile = 0x0010
	smCxSmIcon     = 49
	smCySmIcon     = 50

	mfString    = 0x0000
	mfGrayed    = 0x0001
	mfSeparator = 0x0800

	miimState  = 0x00000001
	miimID     = 0x00000002
	miimFType  = 0x00000100
	miimString = 0x00000040
	miimBitmap = 0x00000080

	mftString    = 0x00000000
	mftSeparator = 0x00000800
	mfsEnabled   = 0x00000000
	mfsGrayed    = 0x00000003
	mfsDefault   = 0x00001000

	biRGB         = 0
	dibRGBColors  = 0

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

	notifyIconVersion4 = 4

	mbYesNo         = 0x04
	mbIconWarning   = 0x30
	mbDefButton2    = 0x100
	mbSetForeground = 0x10000
	mbTopMost       = 0x40000
	idYes           = 6
)

type point struct{ X, Y int32 }

type menuItemInfo struct {
	Size         uint32
	Mask         uint32
	Type         uint32
	State        uint32
	ID           uint32
	SubMenu      windows.Handle
	BmpChecked   windows.Handle
	BmpUnchecked windows.Handle
	ItemData     uintptr
	TypeData     *uint16
	Cch          uint32
	BmpItem      windows.Handle
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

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

func u16(s string) *uint16 {
	p, _ := windows.UTF16PtrFromString(s)
	return p
}

func loWord(v uintptr) uint32 { return uint32(v & 0xFFFF) }

type winUI struct{}

func newUI() UI { return winUI{} }

type winTray struct {
	ctx      context.Context
	p        *Provider
	menu     *Menu
	hwnd     windows.HWND
	nid      notifyIconData
	icon     windows.Handle
	icoDark  string // white crown, for a dark taskbar
	icoLight string // black crown, for a light taskbar
	created  uint32 // TaskbarCreated
	cmds     map[uintptr]string
}

// lightTaskbar reports whether the taskbar uses the light theme.
func lightTaskbar() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("SystemUsesLightTheme")
	return err == nil && v == 1
}

func (winUI) Run(ctx context.Context, p *Provider) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dir := filepath.Join(p.Home, "app")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	t := &winTray{ctx: ctx, p: p, menu: NewMenu(p), cmds: map[uintptr]string{},
		icoDark: filepath.Join(dir, "tray-dark.ico"), icoLight: filepath.Join(dir, "tray-light.ico")}
	if err := writeFileIfChanged(t.icoDark, ICO(White)); err != nil {
		return err
	}
	if err := writeFileIfChanged(t.icoLight, ICO(Black)); err != nil {
		return err
	}
	cls := "SyreTray"
	wc := wndClassEx{Size: uint32(unsafe.Sizeof(wndClassEx{})), WndProc: windows.NewCallback(t.wndProc), ClassName: u16(cls)}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	h, _, err := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(u16(cls))), 0, 0, 0, 0, 0, 0, hwndMessage, 0, 0, 0)
	if h == 0 {
		return err
	}
	t.hwnd = windows.HWND(h)
	r, _, _ := procRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(u16("TaskbarCreated"))))
	t.created = uint32(r)
	t.addIcon()
	t.menu.Start(ctx)
	go func() {
		for {
			select {
			case <-ctx.Done():
				procPostMessageW.Call(uintptr(t.hwnd), wmStop, 0, 0)
				return
			case <-t.menu.Changed():
				procPostMessageW.Call(uintptr(t.hwnd), wmTip, 0, 0)
			}
		}
	}()
	var m msg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	return nil
}

func writeFileIfChanged(path string, b []byte) error {
	if have, err := os.ReadFile(path); err == nil && string(have) == string(b) {
		return nil
	}
	return os.WriteFile(path, b, 0o644)
}

func (t *winTray) loadIcon() windows.Handle {
	path := t.icoDark
	if lightTaskbar() {
		path = t.icoLight
	}
	cx, _, _ := procGetSystemMetrics.Call(smCxSmIcon)
	cy, _, _ := procGetSystemMetrics.Call(smCySmIcon)
	h, _, _ := procLoadImageW.Call(0, uintptr(unsafe.Pointer(u16(path))), imageIcon, cx, cy, lrLoadFromFile)
	return windows.Handle(h)
}

func (t *winTray) setTip(s string) {
	tip, _ := windows.UTF16FromString(s)
	if len(tip) > len(t.nid.Tip) {
		tip = append(tip[:len(t.nid.Tip)-1], 0)
	}
	t.nid.Tip = [128]uint16{}
	copy(t.nid.Tip[:], tip)
}

func (t *winTray) addIcon() {
	if t.icon != 0 {
		procDestroyIcon.Call(uintptr(t.icon))
	}
	t.icon = t.loadIcon()
	t.nid = notifyIconData{
		Size: uint32(unsafe.Sizeof(notifyIconData{})), Wnd: t.hwnd, ID: 1,
		Flags: nifMessage | nifIcon | nifTip | nifShowTip, CallbackMessage: wmTray, Icon: t.icon,
	}
	t.setTip(t.menu.Tooltip())
	procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&t.nid)))
	t.nid.Version = notifyIconVersion4
	procShellNotifyIconW.Call(nimSetVersion, uintptr(unsafe.Pointer(&t.nid)))
}

func (t *winTray) modify() {
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&t.nid)))
}

func (t *winTray) wndProc(hwnd windows.HWND, m uint32, w, l uintptr) uintptr {
	switch m {
	case wmTray:
		switch loWord(l) {
		case wmLButtonUp, ninSelect, ninKeySelect:
			s := t.menu.Snapshot()
			if t.p.CanOpen(s) {
				go func() { _ = t.p.Open("") }()
			} else {
				t.showMenu()
			}
		case wmRButtonUp, wmContextMenu:
			t.showMenu()
		}
		return 0
	case wmTip:
		t.setTip(t.menu.Tooltip())
		t.modify()
		return 0
	case wmSettingChange:
		// The theme may have changed: pick the icon for the taskbar's.
		if t.icon != 0 {
			procDestroyIcon.Call(uintptr(t.icon))
		}
		t.icon = t.loadIcon()
		t.nid.Icon = t.icon
		t.modify()
		return 0
	case wmStop:
		procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&t.nid)))
		procDestroyWindow.Call(uintptr(hwnd))
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	default:
		if m == t.created && m != 0 {
			t.addIcon() // Explorer restarted
			return 0
		}
	}
	r, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(m), w, l)
	return r
}

// showMenu refreshes the snapshot (briefly) and tracks the popup menu.
func (t *winTray) showMenu() {
	t.menu.RefreshWait(t.ctx, 1500*time.Millisecond)
	items := t.menu.Items()
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)
	t.cmds = map[uintptr]string{}
	next := uintptr(100)
	dotSize := menuIconSize()
	bitmaps := map[string]windows.Handle{}
	defer func() {
		for _, h := range bitmaps {
			if h != 0 {
				procDeleteObject.Call(uintptr(h))
			}
		}
	}()
	for pos, it := range items {
		if it.Separator {
			procAppendMenuW.Call(menu, mfSeparator, 0, 0)
			continue
		}
		id := uintptr(0)
		disabled := it.ID == "" || it.Disabled
		if !disabled {
			id = next
			next++
			t.cmds[id] = it.ID
		}
		if it.Dot != "" {
			bmp, ok := bitmaps[it.Dot]
			if !ok {
				bmp = dotBitmap(dotSize, HeatDotColor(it.Dot))
				bitmaps[it.Dot] = bmp
			}
			label := it.Label
			if label == "" {
				label = it.Title
			}
			if bmp != 0 && insertBitmapMenuItem(menu, uint32(pos), uint32(id), label, disabled, it.Default, bmp) {
				continue
			}
		}
		flags := uintptr(mfString)
		if disabled {
			flags |= mfGrayed
		}
		procAppendMenuW.Call(menu, flags, id, uintptr(unsafe.Pointer(u16(it.Title))))
		if it.Default && id != 0 {
			procSetMenuDefaultItem.Call(menu, id, 0)
		}
	}
	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForegroundWindow.Call(uintptr(t.hwnd))
	cmd, _, _ := procTrackPopupMenu.Call(menu, tpmRightButton|tpmBottomAlign|tpmReturnCmd,
		uintptr(pt.X), uintptr(pt.Y), 0, uintptr(t.hwnd), 0)
	procPostMessageW.Call(uintptr(t.hwnd), wmNull, 0, 0)
	if id, ok := t.cmds[cmd]; ok {
		go func() {
			exit, _ := t.menu.Activate(t.ctx, id, confirmBox)
			if exit {
				quitDesktopApp(t.p.Home)
				procPostMessageW.Call(uintptr(t.hwnd), wmStop, 0, 0)
			}
		}()
	}
}

func menuIconSize() int {
	cx, _, _ := procGetSystemMetrics.Call(smCxSmIcon)
	if int(cx) < 16 {
		return 16
	}
	return int(cx)
}

// dotBitmap creates a 32-bit top-down premultiplied-alpha DIB section of an anti-aliased
// coloured orb so Win32 TrackPopupMenu renders it in full colour (GDI draws emoji text
// in monochrome). Caller must free the returned handle with DeleteObject.
func dotBitmap(size int, c color.NRGBA) windows.Handle {
	if size <= 0 {
		return 0
	}
	bih := bitmapInfoHeader{
		Size:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		Width:       int32(size),
		Height:      -int32(size), // top-down DIB
		Planes:      1,
		BitCount:    32,
		Compression: biRGB,
	}
	var bits unsafe.Pointer
	h, _, _ := procCreateDIBSection.Call(0, uintptr(unsafe.Pointer(&bih)), dibRGBColors, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if h == 0 || bits == nil {
		return 0
	}
	img := DotIcon(size, c)
	dst := unsafe.Slice((*byte)(bits), size*size*4)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			p := img.NRGBAAt(x, y)
			off := (y*size + x) * 4
			a := uint32(p.A)
			dst[off+0] = byte((uint32(p.B)*a + 127) / 255)
			dst[off+1] = byte((uint32(p.G)*a + 127) / 255)
			dst[off+2] = byte((uint32(p.R)*a + 127) / 255)
			dst[off+3] = p.A
		}
	}
	return windows.Handle(h)
}

func insertBitmapMenuItem(menu uintptr, pos, id uint32, title string, disabled, def bool, bmp windows.Handle) bool {
	state := uint32(mfsEnabled)
	if disabled {
		state |= mfsGrayed
	}
	if def && id != 0 {
		state |= mfsDefault
	}
	mii := menuItemInfo{
		Size:     uint32(unsafe.Sizeof(menuItemInfo{})),
		Mask:     miimFType | miimState | miimID | miimString | miimBitmap,
		Type:     mftString,
		State:    state,
		ID:       id,
		TypeData: u16(title),
		BmpItem:  bmp,
	}
	r, _, _ := procInsertMenuItemW.Call(menu, uintptr(pos), 1, uintptr(unsafe.Pointer(&mii)))
	return r != 0
}

// confirmBox is a native warning MessageBox: Yes to go ahead, No (the default) not.
func confirmBox(title, message, confirm string) bool {
	text := message + "\n\n" + confirm + "?"
	r, _, _ := procMessageBoxW.Call(0, uintptr(unsafe.Pointer(u16(text))), uintptr(unsafe.Pointer(u16(title))),
		mbYesNo|mbIconWarning|mbDefButton2|mbSetForeground|mbTopMost)
	return r == idYes
}

// quitDesktopApp closes the Syre app window of home, if it runs (Quit stops Syre).
func quitDesktopApp(home string) {
	inst := winapp.InstanceFor(home)
	h, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(u16(inst.Class))), 0)
	if h != 0 {
		procPostMessageW.Call(h, winapp.MsgQuit, 0, 0)
	}
}
