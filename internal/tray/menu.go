package tray

import (
	"context"
	"sync"
	"time"
)

// Item is one menu entry; every platform shell renders the same list.
type Item struct {
	ID        string `json:"id,omitempty"`
	Title     string `json:"title,omitempty"`
	Disabled  bool   `json:"disabled,omitempty"`
	Separator bool   `json:"separator,omitempty"`
	// Default is the bold entry a click on the icon does (Open Syre).
	Default bool `json:"default,omitempty"`
	// Dot is an optional load/status indicator ("light", "medium", "heavy", "offline")
	// for shells (such as Windows) that draw a bitmap icon instead of a text emoji.
	Dot string `json:"-"`
	// Label is Title without the leading load dot emoji when Dot is set.
	Label string `json:"-"`
}

// Menu item ids.
const (
	ItemOpen     = "open"
	ItemSettings = "settings"
	ItemUpdates  = "updates"
	ItemQuit     = "quit"
	itemMachine  = "machine:"
)

// BuildMenu is the menu for s.
func BuildMenu(s Snapshot, canOpen bool) []Item {
	var items []Item
	sep := Item{Separator: true}
	if s.Mode == ModeHub {
		if canOpen {
			items = append(items,
				Item{ID: ItemOpen, Title: "Open Syre", Default: true},
				sep,
				Item{ID: ItemSettings, Title: "Settings…"},
			)
			upd := "Check for Updates…"
			if s.UpdateAvailable != "" {
				upd = "Update to Syre " + s.UpdateAvailable + "…"
			}
			items = append(items, Item{ID: ItemUpdates, Title: upd}, sep)
		}
		if s.Error != "" {
			items = append(items, Item{Title: s.Error, Disabled: true})
		} else if len(s.Machines) == 0 {
			items = append(items, Item{Title: "No machines yet", Disabled: true})
		} else {
			items = append(items, Item{Title: "Machines", Disabled: true})
			for _, m := range s.Machines {
				it := Item{
					Title:    MachineLine(m),
					Label:    MachineLabel(m),
					Dot:      LoadDotKind(m.LoadLevel, m.Status),
					Disabled: !canOpen || m.SID == "",
				}
				if !it.Disabled {
					it.ID = itemMachine + m.SID
				}
				items = append(items, it)
			}
		}
		items = append(items, sep, Item{ID: ItemQuit, Title: "Quit Syre…"})
		return items
	}
	if s.Error != "" {
		items = append(items, Item{Title: s.Error, Disabled: true})
	} else {
		items = append(items, Item{Title: LinkLine(s), Disabled: true})
		for _, m := range s.Machines {
			items = append(items, Item{
				Title:    MachineLine(m),
				Label:    MachineLabel(m),
				Dot:      LoadDotKind(m.LoadLevel, m.Status),
				Disabled: true,
			})
		}
	}
	items = append(items, sep, Item{ID: ItemQuit, Title: "Quit Syred…"})
	return items
}

// Confirm asks the user to confirm (a native dialog); true to go ahead.
type Confirm func(title, message, confirm string) bool

// Menu keeps the latest snapshot fresh for the shells and runs their clicks.
type Menu struct {
	P *Provider

	mu      sync.Mutex
	snap    Snapshot
	have    bool
	changed chan struct{}
	kick    chan struct{}
}

// NewMenu returns a Menu for p; call Start to keep it fresh.
func NewMenu(p *Provider) *Menu {
	return &Menu{P: p, changed: make(chan struct{}, 1), kick: make(chan struct{}, 1)}
}

// Start refreshes the snapshot every 10 s and whenever Refresh asks, until ctx ends.
func (m *Menu) Start(ctx context.Context) {
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			m.refresh(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-m.kick:
			}
		}
	}()
}

func (m *Menu) refresh(ctx context.Context) {
	s := m.P.Snapshot(ctx)
	s.Sort()
	m.mu.Lock()
	m.snap, m.have = s, true
	m.mu.Unlock()
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

// Refresh asks for a new snapshot now (the menu is opening).
func (m *Menu) Refresh() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// RefreshWait refreshes and waits up to d for the new snapshot.
func (m *Menu) RefreshWait(ctx context.Context, d time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	done := make(chan struct{})
	go func() {
		m.refresh(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Changed signals a new snapshot.
func (m *Menu) Changed() <-chan struct{} { return m.changed }

// Snapshot is the latest snapshot (a placeholder before the first one).
func (m *Menu) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.have {
		mode := ModeSpoke
		if m.P.HubMode() {
			mode = ModeHub
		}
		return Snapshot{Mode: mode, Error: "Reading the status…"}
	}
	return m.snap
}

// Items is the menu for the latest snapshot.
func (m *Menu) Items() []Item {
	s := m.Snapshot()
	return BuildMenu(s, m.P.CanOpen(s))
}

// Tooltip is the icon's tooltip.
func (m *Menu) Tooltip() string {
	s := m.Snapshot()
	if s.Mode == ModeSpoke {
		return "Syred — " + LinkLine(s)
	}
	if s.ActiveTotal > 0 {
		return "Syre — " + itoa(s.ActiveTotal) + " running"
	}
	return "Syre"
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// Activate runs the click on id; Quit asks confirm first. It reports whether the tray
// should exit (after a confirmed Quit).
func (m *Menu) Activate(ctx context.Context, id string, confirm Confirm) (exit bool, err error) {
	s := m.Snapshot()
	switch {
	case id == ItemOpen:
		return false, m.P.Open("")
	case id == ItemSettings:
		return false, m.P.Open("/settings")
	case id == ItemUpdates:
		return false, m.P.Open("/updates")
	case len(id) > len(itemMachine) && id[:len(itemMachine)] == itemMachine:
		return false, m.P.Open("/fleet/" + id[len(itemMachine):])
	case id == ItemQuit:
		title, msg, ok := QuitPrompt(s)
		if confirm != nil && !confirm(title, msg, ok) {
			return false, nil
		}
		return true, m.P.Quit(ctx, s)
	}
	return false, nil
}
