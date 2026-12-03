//go:build windows

package guest

import (
	"context"
	"slices"
	"testing"
)

func TestWSLDriverListAndDefaultFromRegistryStub(t *testing.T) {
	orig := readWSLLxssRegistry
	t.Cleanup(func() { readWSLLxssRegistry = orig })

	readWSLLxssRegistry = func() (string, []wslRegDistro, bool) {
		return "Ubuntu-24.04", []wslRegDistro{
			{GUID: "{1}", Name: "Ubuntu-24.04", Version: 2, IsDefault: true},
			{GUID: "{2}", Name: "Arch", Version: 2, IsDefault: false},
		}, true
	}

	def, ok := DefaultWSLDistro()
	if !ok || def != "Ubuntu-24.04" {
		t.Fatalf("DefaultWSLDistro = (%q, %v), want (Ubuntu-24.04, true)", def, ok)
	}

	d := &WSLDriver{WSLBin: "wsl.exe"}
	guests, err := d.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(guests) != 2 {
		t.Fatalf("expected 2 guests, got %d", len(guests))
	}
	if guests[0].Target != "Ubuntu-24.04" || !guests[0].IsDefault || guests[0].Kind != KindWSL || guests[0].OS != "linux" {
		t.Fatalf("unexpected first guest: %+v", guests[0])
	}
	if guests[1].Target != "Arch" || guests[1].IsDefault {
		t.Fatalf("unexpected second guest: %+v", guests[1])
	}
}

func TestWSLDriverAttachCmd(t *testing.T) {
	d := &WSLDriver{WSLBin: `C:\Windows\System32\wsl.exe`}
	cmd, err := d.AttachCmd(context.Background(), Entry{
		WorkerID: "0195c8a2-0000-7000-8000-000000000001",
		Kind:     KindWSL,
		Target:   "Ubuntu-24.04",
		User:     "bryan",
		Exe:      "/home/bryan/.local/bin/syred",
	})
	if err != nil {
		t.Fatalf("AttachCmd: %v", err)
	}
	wantArgs := []string{
		`C:\Windows\System32\wsl.exe`,
		"-d", "Ubuntu-24.04",
		"-u", "bryan",
		"--",
		"/home/bryan/.local/bin/syred", "attach", "0195c8a2-0000-7000-8000-000000000001",
	}
	if !slices.Equal(cmd.Args, wantArgs) {
		t.Fatalf("cmd.Args = %v, want %v", cmd.Args, wantArgs)
	}
	if !slices.Contains(cmd.Env, "WSL_UTF8=1") {
		t.Fatalf("expected WSL_UTF8=1 in cmd.Env")
	}
}
