package tray

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

// The Linux shell (SYR-84GBB): a StatusNotifierItem (org.kde.StatusNotifierItem) with a
// com.canonical.dbusmenu menu on the session bus, pure Go. KDE Plasma, GNOME with the
// AppIndicator extension, XFCE, Waybar and others show it. Without a session bus or a
// StatusNotifierWatcher it exits quietly. The icon is the crown as a symbolic icon
// (IconThemePath, so panels can recolour it) with an ARGB pixmap as the fallback. The
// menu is refreshed on AboutToShow. Quit asks with zenity or kdialog; without either it
// becomes a submenu whose one item confirms.

const (
	sniPath     = dbus.ObjectPath("/StatusNotifierItem")
	menuPath    = dbus.ObjectPath("/MenuBar")
	sniIface    = "org.kde.StatusNotifierItem"
	menuIface   = "com.canonical.dbusmenu"
	watcherName = "org.kde.StatusNotifierWatcher"
	iconName    = "syre-tray-symbolic"
	quitConfirm = "quit-confirmed"
)

type linuxUI struct{}

func newUI() UI { return linuxUI{} }

// pixmap is one IconPixmap entry: width, height, ARGB32 big-endian.
type pixmap struct {
	W, H int32
	Data []byte
}

// tooltip is the ToolTip property: icon name, pixmaps, title, text.
type tooltip struct {
	Icon   string
	Pixmap []pixmap
	Title  string
	Text   string
}

// layout is one dbusmenu node: (ia{sv}av).
type layout struct {
	ID       int32
	Props    map[string]dbus.Variant
	Children []dbus.Variant
}

type sni struct {
	t *linuxTray
}

type linuxTray struct {
	ctx    context.Context
	conn   *dbus.Conn
	name   string
	menu   *Menu
	props  *prop.Properties
	mu     sync.Mutex
	rev    uint32
	ids    map[int32]string
	ask    func(title, message, confirm string) (bool, bool) // ok, available
	cancel context.CancelFunc
}

func (linuxUI) Run(ctx context.Context, p *Provider) error {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil // no session bus: no tray, quietly
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t := &linuxTray{ctx: ctx, conn: conn, menu: NewMenu(p), ids: map[int32]string{}, ask: askDialog, cancel: cancel}
	t.name = fmt.Sprintf("org.kde.StatusNotifierItem-%d-1", os.Getpid())
	if _, err := conn.RequestName(t.name, dbus.NameFlagDoNotQueue); err != nil {
		return err
	}
	themeDir := filepath.Join(p.Home, "app", "icons")
	iconDir := filepath.Join(themeDir, "hicolor", "scalable", "apps")
	if err := os.MkdirAll(iconDir, 0o700); err == nil {
		_ = os.WriteFile(filepath.Join(iconDir, iconName+".svg"), CrownSVG("#bebebe"), 0o644)
	}
	pix := []pixmap{}
	for _, s := range []int{22, 44} {
		pix = append(pix, pixmap{int32(s), int32(s), ARGB32(Crown(s, s, float64(s)/11, White))})
	}
	if err := conn.Export(sni{t}, sniPath, sniIface); err != nil {
		return err
	}
	t.props, err = prop.Export(conn, sniPath, prop.Map{sniIface: {
		"Category":          {Value: "ApplicationStatus", Emit: prop.EmitTrue},
		"Id":                {Value: "syre", Emit: prop.EmitTrue},
		"Title":             {Value: "Syre", Emit: prop.EmitTrue},
		"Status":            {Value: "Active", Emit: prop.EmitTrue},
		"WindowId":          {Value: int32(0), Emit: prop.EmitTrue},
		"IconName":          {Value: iconName, Emit: prop.EmitTrue},
		"IconThemePath":     {Value: themeDir, Emit: prop.EmitTrue},
		"IconPixmap":        {Value: pix, Emit: prop.EmitTrue},
		"OverlayIconName":   {Value: "", Emit: prop.EmitTrue},
		"AttentionIconName": {Value: "", Emit: prop.EmitTrue},
		"ToolTip":           {Value: tooltip{Title: "Syre"}, Emit: prop.EmitTrue},
		"ItemIsMenu":        {Value: false, Emit: prop.EmitTrue},
		"Menu":              {Value: menuPath, Emit: prop.EmitTrue},
	}})
	if err != nil {
		return err
	}
	if err := conn.Export(dbusMenu{t}, menuPath, menuIface); err != nil {
		return err
	}
	if _, err := prop.Export(conn, menuPath, prop.Map{menuIface: {
		"Version":       {Value: uint32(3), Emit: prop.EmitTrue},
		"TextDirection": {Value: "ltr", Emit: prop.EmitTrue},
		"Status":        {Value: "normal", Emit: prop.EmitTrue},
		"IconThemePath": {Value: []string{}, Emit: prop.EmitTrue},
	}}); err != nil {
		return err
	}
	if !t.register() {
		return nil // no StatusNotifierWatcher: the desktop shows no tray icons
	}
	// Re-register when the panel (the watcher) restarts.
	_ = conn.AddMatchSignal(dbus.WithMatchInterface("org.freedesktop.DBus"), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, watcherName))
	sig := make(chan *dbus.Signal, 8)
	conn.Signal(sig)
	t.menu.Start(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case s := <-sig:
			if s != nil && s.Name == "org.freedesktop.DBus.NameOwnerChanged" && len(s.Body) == 3 {
				if owner, _ := s.Body[2].(string); owner != "" {
					t.register()
				}
			}
		case <-t.menu.Changed():
			t.layoutUpdated()
			_ = t.props.Set(sniIface, "ToolTip", dbus.MakeVariant(tooltip{Title: "Syre", Text: t.menu.Tooltip()}))
			_ = t.conn.Emit(sniPath, sniIface+".NewToolTip")
		}
	}
}

func (t *linuxTray) register() bool {
	obj := t.conn.Object(watcherName, "/StatusNotifierWatcher")
	return obj.Call(watcherName+".RegisterStatusNotifierItem", 0, t.name).Err == nil
}

func (t *linuxTray) layoutUpdated() {
	t.mu.Lock()
	t.rev++
	rev := t.rev
	t.mu.Unlock()
	_ = t.conn.Emit(menuPath, menuIface+".LayoutUpdated", rev, int32(0))
}

// --- org.kde.StatusNotifierItem ---------------------------------------------------

// Activate is a primary click: open Syre on a hub machine.
func (s sni) Activate(x, y int32) *dbus.Error {
	snap := s.t.menu.Snapshot()
	if s.t.menu.P.CanOpen(snap) {
		go func() { _ = s.t.menu.P.Open("") }()
	}
	return nil
}

func (s sni) SecondaryActivate(x, y int32) *dbus.Error { return nil }
func (s sni) ContextMenu(x, y int32) *dbus.Error       { return nil }
func (s sni) Scroll(delta int32, orientation string) *dbus.Error {
	return nil
}

// --- com.canonical.dbusmenu -------------------------------------------------------

type dbusMenu struct{ t *linuxTray }

// build is the menu's layout; ids maps item ids to menu actions.
func (t *linuxTray) build() layout {
	items := t.menu.Items()
	_, haveDialog := t.ask("", "", "")
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ids = map[int32]string{}
	root := layout{ID: 0, Props: map[string]dbus.Variant{"children-display": dbus.MakeVariant("submenu")}}
	next := int32(1)
	for _, it := range items {
		props := map[string]dbus.Variant{}
		id := next
		next++
		if it.Separator {
			props["type"] = dbus.MakeVariant("separator")
		} else {
			props["label"] = dbus.MakeVariant(escapeLabel(it.Title))
			props["enabled"] = dbus.MakeVariant(it.ID != "" && !it.Disabled)
			if it.ID != "" {
				t.ids[id] = it.ID
			}
		}
		node := layout{ID: id, Props: props, Children: []dbus.Variant{}}
		if it.ID == ItemQuit && !haveDialog {
			// No dialog tool: the confirmation is a submenu item.
			props["children-display"] = dbus.MakeVariant("submenu")
			cid := next
			next++
			title, _, ok := QuitPrompt(t.menu.Snapshot())
			_ = title
			t.ids[cid] = quitConfirm
			node.Children = append(node.Children, dbus.MakeVariant(layout{ID: cid, Props: map[string]dbus.Variant{
				"label": dbus.MakeVariant(ok + " (no new work runs until it starts again)"), "enabled": dbus.MakeVariant(true),
			}, Children: []dbus.Variant{}}))
			delete(t.ids, id)
		}
		root.Children = append(root.Children, dbus.MakeVariant(node))
	}
	return root
}

// escapeLabel doubles underscores (dbusmenu labels use _ for mnemonics).
func escapeLabel(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r == '_' {
			out = append(out, '_')
		}
		out = append(out, r)
	}
	return string(out)
}

func (m dbusMenu) GetLayout(parentID int32, depth int32, names []string) (uint32, layout, *dbus.Error) {
	root := m.t.build()
	m.t.mu.Lock()
	rev := m.t.rev
	m.t.mu.Unlock()
	if parentID == 0 {
		return rev, root, nil
	}
	for _, c := range root.Children {
		if l, ok := c.Value().(layout); ok && l.ID == parentID {
			return rev, l, nil
		}
	}
	return rev, layout{ID: parentID, Props: map[string]dbus.Variant{}, Children: []dbus.Variant{}}, nil
}

type groupProps struct {
	ID    int32
	Props map[string]dbus.Variant
}

func (m dbusMenu) GetGroupProperties(ids []int32, names []string) ([]groupProps, *dbus.Error) {
	root := m.t.build()
	var out []groupProps
	var walk func(l layout)
	walk = func(l layout) {
		for _, id := range ids {
			if id == l.ID {
				out = append(out, groupProps{l.ID, l.Props})
			}
		}
		for _, c := range l.Children {
			if cl, ok := c.Value().(layout); ok {
				walk(cl)
			}
		}
	}
	walk(root)
	return out, nil
}

func (m dbusMenu) GetProperty(id int32, name string) (dbus.Variant, *dbus.Error) {
	props, _ := m.GetGroupProperties([]int32{id}, []string{name})
	if len(props) == 1 {
		if v, ok := props[0].Props[name]; ok {
			return v, nil
		}
	}
	return dbus.MakeVariant(""), nil
}

func (m dbusMenu) Event(id int32, eventID string, data dbus.Variant, timestamp uint32) *dbus.Error {
	if eventID != "clicked" {
		return nil
	}
	m.t.mu.Lock()
	action := m.t.ids[id]
	m.t.mu.Unlock()
	if action == "" {
		return nil
	}
	go m.t.activate(action)
	return nil
}

type menuEvent struct {
	ID        int32
	EventID   string
	Data      dbus.Variant
	Timestamp uint32
}

func (m dbusMenu) EventGroup(events []menuEvent) ([]int32, *dbus.Error) {
	for _, e := range events {
		_ = m.Event(e.ID, e.EventID, e.Data, e.Timestamp)
	}
	return []int32{}, nil
}

func (m dbusMenu) AboutToShow(id int32) (bool, *dbus.Error) {
	m.t.menu.Refresh()
	return false, nil
}

func (m dbusMenu) AboutToShowGroup(ids []int32) ([]int32, []int32, *dbus.Error) {
	m.t.menu.Refresh()
	return []int32{}, []int32{}, nil
}

func (t *linuxTray) activate(action string) {
	id, confirm := action, Confirm(func(title, message, ok string) bool {
		yes, _ := t.ask(title, message, ok)
		return yes
	})
	if action == quitConfirm {
		id, confirm = ItemQuit, func(string, string, string) bool { return true }
	}
	if exit, _ := t.menu.Activate(t.ctx, id, confirm); exit {
		t.cancel()
	}
}

// askDialog asks with zenity or kdialog. available is false when neither is installed
// (called with an empty title only to find that out).
func askDialog(title, message, confirm string) (ok, available bool) {
	if z, err := exec.LookPath("zenity"); err == nil {
		if title == "" {
			return false, true
		}
		err := exec.Command(z, "--question", "--title="+title, "--text="+message, "--ok-label="+confirm,
			"--cancel-label=Cancel", "--icon-name=dialog-warning", "--default-cancel").Run()
		return err == nil, true
	}
	if k, err := exec.LookPath("kdialog"); err == nil {
		if title == "" {
			return false, true
		}
		err := exec.Command(k, "--title", title, "--warningyesno", message, "--yes-label", confirm, "--no-label", "Cancel").Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return false, true
		}
		return err == nil, true
	}
	return false, false
}
