package tray

import (
	"context"
	"strings"
	"testing"
)

func TestBuildMenuHub(t *testing.T) {
	s := Snapshot{Mode: ModeHub, UpdateAvailable: "0.6.0", Machines: []Machine{
		{Name: "studio", SID: "m-1", Status: "online", HeatScore: 0.82, HeatLevel: "hot", Active: 3, Max: 4},
		{Name: "pi", SID: "m-2", Status: "offline"},
	}}
	items := BuildMenu(s, true)
	var titles []string
	for _, it := range items {
		titles = append(titles, it.Title)
	}
	got := strings.Join(titles, "|")
	for _, want := range []string{"Open Syre", "Settings…", "Update to Syre 0.6.0…", "Machines", "studio — 3/4 slots · 82% load", "pi — offline", "Quit Syre…"} {
		if !strings.Contains(got, want) {
			t.Errorf("menu lacks %q: %s", want, got)
		}
	}
	if !items[0].Default {
		t.Error("Open Syre is not the default item")
	}
	if !items[1].Separator || items[2].Title != "Settings…" {
		t.Errorf("no divider between Open Syre and Settings…: %s", got)
	}
}

func TestBuildMenuSpoke(t *testing.T) {
	s := Snapshot{Mode: ModeSpoke, HubConnected: true, HubHost: "desk", Machines: []Machine{{Name: "pi", Status: "online", Active: 1, Max: 2}}}
	items := BuildMenu(s, false)
	for _, it := range items {
		switch it.ID {
		case ItemOpen, ItemSettings, ItemUpdates:
			t.Errorf("a spoke offers %s", it.ID)
		}
	}
	if items[0].Title != "Connected to desk" || items[len(items)-1].Title != "Quit Syred…" {
		t.Errorf("menu %+v", items)
	}
}

func TestActivateQuitConfirms(t *testing.T) {
	var ran []string
	p := &Provider{Home: t.TempDir(), Bin: Binaries{Syre: "/x/syre", Syred: "/x/syred"},
		run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			ran = append(ran, name+" "+strings.Join(args, " "))
			if len(args) > 0 && args[0] == "tray-status" {
				return []byte(`{"mode":"spoke","hub_connected":true}`), nil
			}
			return nil, nil
		}}
	m := NewMenu(p)
	m.refresh(context.Background())
	exit, _ := m.Activate(context.Background(), ItemQuit, func(string, string, string) bool { return false })
	if exit || len(ran) != 1 {
		t.Fatalf("a declined quit ran %v", ran)
	}
	exit, _ = m.Activate(context.Background(), ItemQuit, func(string, string, string) bool { return true })
	if !exit || ran[len(ran)-1] != "/x/syred stop" {
		t.Fatalf("quit ran %v", ran)
	}
}

func TestNoTrayUnderTest(t *testing.T) {
	if WantsTray(nil) {
		t.Fatal("a test binary wants a tray")
	}
}

func TestLockIsPerHome(t *testing.T) {
	home := t.TempDir()
	rel, err := Lock(home)
	if err != nil {
		t.Fatal(err)
	}
	if !Locked(home) {
		t.Fatal("a held lock is not reported")
	}
	if _, err := Lock(home); err != ErrLocked {
		t.Fatalf("second lock: %v", err)
	}
	rel()
	rel() // idempotent
	if Locked(home) {
		t.Fatal("released lock still held")
	}
}

func TestCrownIcons(t *testing.T) {
	if b := TemplatePNG(18); len(b) < 100 {
		t.Fatal("no template PNG")
	}
	ico := ICO(White)
	if len(ico) < 100 || ico[2] != 1 || ico[4] != 5 {
		t.Fatalf("bad ICO header % x", ico[:6])
	}
	img := Crown(32, 32, 2, Black)
	if img.NRGBAAt(16, 20).A == 0 || img.NRGBAAt(0, 0).A != 0 {
		t.Fatal("crown not drawn where expected")
	}
}
