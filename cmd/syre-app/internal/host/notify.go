package host

import (
	"errors"
	"sync"

	"github.com/BryanSant/syre/internal/desktop"
	"github.com/godbus/dbus/v5"
)

// Desktop notifications through org.freedesktop.Notifications on the session bus.

const (
	notifyDest      = "org.freedesktop.Notifications"
	notifyPath      = "/org/freedesktop/Notifications"
	notifyIface     = "org.freedesktop.Notifications"
	notifyAppName   = "Syre"
	notifyIcon      = "syre"
	notifyDefault   = "default"
	notifyTimeoutMs = int32(-1) // the server's default
)

// NotifyCall is one org.freedesktop.Notifications.Notify call.
type NotifyCall struct {
	ReplacesID uint32
	Summary    string
	Body       string
}

// Bus sends Notify and delivers the server's signals (tests replace it).
type Bus interface {
	// Notify shows n and returns the notification's id.
	Notify(n NotifyCall) (uint32, error)
}

// Notifications maps notify messages onto desktop notifications: the same tag replaces
// the earlier notification (replaces_id), and a click (the "default" action) calls
// OnClick with the message's url and the activation token the server gave, if any.
type Notifications struct {
	// OnClick runs on the bus's goroutine: hand it to the GTK thread.
	OnClick func(url, activationToken string)
	// Connect opens the bus the first time a notification is shown.
	Connect func(n *Notifications) (Bus, error)

	mu     sync.Mutex
	bus    Bus
	byTag  map[string]uint32 // tag -> id of its notification
	urls   map[uint32]string // id -> url to open on a click
	tokens map[uint32]string // id -> xdg-activation token (ActivationToken)
}

// NewNotifications uses the session bus.
func NewNotifications(onClick func(url, token string)) *Notifications {
	return &Notifications{OnClick: onClick, Connect: connectSessionBus}
}

// Notify shows m (a notify message) as a desktop notification.
func (n *Notifications) Notify(m desktop.Message) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.bus == nil {
		if n.Connect == nil {
			return errors.New("no session bus")
		}
		bus, err := n.Connect(n)
		if err != nil {
			return err
		}
		n.bus = bus
		n.byTag, n.urls, n.tokens = map[string]uint32{}, map[uint32]string{}, map[uint32]string{}
	}
	var replaces uint32
	if m.Tag != "" {
		replaces = n.byTag[m.Tag]
	}
	id, err := n.bus.Notify(NotifyCall{ReplacesID: replaces, Summary: m.Title, Body: m.Body})
	if err != nil {
		return err
	}
	if replaces != 0 && replaces != id {
		n.forget(replaces)
	}
	if m.Tag != "" {
		n.byTag[m.Tag] = id
	}
	n.urls[id] = m.URL
	return nil
}

// ActionInvoked is the server's signal that the user clicked notification id.
func (n *Notifications) ActionInvoked(id uint32, action string) {
	n.mu.Lock()
	url, ok := n.urls[id]
	token := n.tokens[id]
	n.mu.Unlock()
	if !ok || action != notifyDefault || n.OnClick == nil {
		return
	}
	n.OnClick(url, token)
}

// ActivationToken is the server's xdg-activation token for the click that follows.
func (n *Notifications) ActivationToken(id uint32, token string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.urls[id]; ok {
		n.tokens[id] = token
	}
}

// Closed is the server's signal that notification id is gone.
func (n *Notifications) Closed(id uint32) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.forget(id)
}

func (n *Notifications) forget(id uint32) {
	delete(n.urls, id)
	delete(n.tokens, id)
	for tag, v := range n.byTag {
		if v == id {
			delete(n.byTag, tag)
		}
	}
}

// sessionBus is the real Bus.
type sessionBus struct{ conn *dbus.Conn }

func connectSessionBus(n *Notifications) (Bus, error) {
	conn, err := dbus.SessionBusPrivateNoAutoStartup()
	if err != nil {
		return nil, err
	}
	if err := conn.Auth(nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.Hello(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.AddMatchSignal(dbus.WithMatchObjectPath(notifyPath), dbus.WithMatchInterface(notifyIface)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	signals := make(chan *dbus.Signal, 16)
	conn.Signal(signals)
	go func() {
		for s := range signals {
			dispatchSignal(n, s)
		}
	}()
	return sessionBus{conn}, nil
}

// dispatchSignal hands one org.freedesktop.Notifications signal to n.
func dispatchSignal(n *Notifications, s *dbus.Signal) {
	id := func() (uint32, bool) {
		if len(s.Body) < 1 {
			return 0, false
		}
		v, ok := s.Body[0].(uint32)
		return v, ok
	}
	str := func() string {
		if len(s.Body) < 2 {
			return ""
		}
		v, _ := s.Body[1].(string)
		return v
	}
	i, ok := id()
	if !ok {
		return
	}
	switch s.Name {
	case notifyIface + ".ActionInvoked":
		n.ActionInvoked(i, str())
	case notifyIface + ".ActivationToken":
		n.ActivationToken(i, str())
	case notifyIface + ".NotificationClosed":
		n.Closed(i)
	}
}

func (b sessionBus) Notify(c NotifyCall) (uint32, error) {
	hints := map[string]dbus.Variant{"desktop-entry": dbus.MakeVariant("syre")}
	var id uint32
	err := b.conn.Object(notifyDest, notifyPath).Call(notifyIface+".Notify", 0,
		notifyAppName, c.ReplacesID, notifyIcon, c.Summary, c.Body,
		[]string{notifyDefault, "Open"}, hints, notifyTimeoutMs).Store(&id)
	return id, err
}
