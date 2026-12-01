package tray

import (
	"context"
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
	procTrackPopupMenu         = user32.NewProc("TrackPopupMenu")
	procDestroyMenu            = user32.NewProc("DestroyMenu")
	procSetMenuDefaultItem     = user32.NewProc("SetMenuDefaultItem")
	procGetCursorPos           = user32.NewProc("GetCursorPos")
	procRegisterWindowMessageW = user32.NewProc("RegisterWindowMessageW")
	procMessageBoxW            = user32.NewProc("MessageBoxW")
	procFindWindowW            = user32.NewProc("FindWindowW")
	procShellNotifyIconW       = shell32.NewProc("Shell_NotifyIconW")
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
	for _, it := range items {
		if it.Separator {
			procAppendMenuW.Call(menu, mfSeparator, 0, 0)
			continue
		}
		flags := uintptr(mfString)
		id := uintptr(0)
		if it.ID == "" || it.Disabled {
			flags |= mfGrayed
		} else {
			id = next
			next++
			t.cmds[id] = it.ID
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
