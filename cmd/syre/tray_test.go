package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/tray"
)

// syre tray-status without a hub to read says so instead of failing the menu.
func TestHubTraySnapshotWithoutHub(t *testing.T) {
	isolateConfig(t)
	t.Setenv("SYRE_URL", "http://127.0.0.1:1")
	s := hubTraySnapshot(context.Background())
	if s.Mode != tray.ModeHub || s.Error == "" {
		t.Fatalf("snapshot %+v", s)
	}
	var out bytes.Buffer
	if err := printTraySnapshot(&out, tray.Snapshot{Mode: tray.ModeHub, Machines: []tray.Machine{{Name: "box", Status: "online", Active: 1}}}, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "box — 1 active · 0% load") {
		t.Fatalf("text: %q", out.String())
	}
}
