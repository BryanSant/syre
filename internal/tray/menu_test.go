package tray

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildMenuHub(t *testing.T) {
	s := Snapshot{Mode: ModeHub, UpdateAvailable: "0.6.0", Machines: []Machine{
		{Name: "studio", SID: "m1", Status: "online", LoadScore: 0.82, LoadLevel: "heavy", Active: 3},
		{Name: "pi", SID: "m2", Status: "offline"},
	}}
	items := BuildMenu(s, true)
	var titles []string
	for _, it := range items {
		titles = append(titles, it.Title)
	}
	got := strings.Join(titles, "|")
	for _, want := range []string{"Open Syre", "Settings…", "Update to Syre 0.6.0…", "Machines", "studio — 3 active · 82% load", "pi — offline", "Quit Syre…"} {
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
	s := Snapshot{Mode: ModeSpoke, HubConnected: true, HubHost: "desk", Machines: []Machine{{Name: "pi", Status: "online", Active: 1}}}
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
	if _, err := Lock(home); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}
	rel()
	rel() // idempotent
	if Locked(home) {
		t.Fatal("released lock still held")
	}
}

// Asking whether a tray runs creates nothing: `syre uninstall --purge` asks while it
// removes the home.
func TestLockedCreatesNothing(t *testing.T) {
	home := filepath.Join(t.TempDir(), "gone")
	if Locked(home) {
		t.Fatal("a home without a lock file is locked")
	}
	if _, ok := Current(home); ok {
		t.Fatal("a home without a lock file has a tray")
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("the probe created %s (%v)", home, err)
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

func TestLoadDotsBlueToRed(t *testing.T) {
	cases := []struct {
		level, status, wantDot, wantKind string
	}{
		{"light", "online", "🔵", "light"},
		{"", "online", "🔵", "light"},
		{"medium", "online", "🟠", "medium"},
		{"heavy", "online", "🔴", "heavy"},
		{"light", "offline", "⚪", "offline"},
		{"heavy", "offline", "⚪", "offline"},
	}
	for _, tc := range cases {
		if got := LoadDot(tc.level, tc.status); got != tc.wantDot {
			t.Errorf("LoadDot(%q, %q) = %q, want %q", tc.level, tc.status, got, tc.wantDot)
		}
		if got := LoadDotKind(tc.level, tc.status); got != tc.wantKind {
			t.Errorf("LoadDotKind(%q, %q) = %q, want %q", tc.level, tc.status, got, tc.wantKind)
		}
	}
	img := DotIcon(16, LoadDotColor("light"))
	center := img.NRGBAAt(8, 8)
	if center.A != 255 || center.B <= center.G || center.B <= center.R {
		t.Errorf("light dot center = %+v, want opaque blue", center)
	}
	if corner := img.NRGBAAt(0, 0); corner.A != 0 {
		t.Errorf("dot corner alpha = %d, want 0", corner.A)
	}
}

func TestBuildMenuMachineDots(t *testing.T) {
	s := Snapshot{Mode: ModeHub, Machines: []Machine{
		{Name: "bocabox", SID: "m1", Status: "online", LoadScore: 0.34, LoadLevel: "light"},
		{Name: "pi", SID: "m2", Status: "offline"},
	}}
	items := BuildMenu(s, true)
	var dots []string
	for _, it := range items {
		if it.Dot != "" {
			dots = append(dots, it.Dot+":"+it.Label)
			if strings.HasPrefix(it.Label, "🔵") || strings.HasPrefix(it.Label, "⚪") {
				t.Errorf("Label should not contain leading emoji: %q", it.Label)
			}
		}
	}
	if got := strings.Join(dots, "|"); got != "light:bocabox — 0 active · 34% load|offline:pi — offline" {
		t.Errorf("machine dots = %q", got)
	}
}
