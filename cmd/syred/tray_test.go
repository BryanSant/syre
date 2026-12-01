package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/running"
	"github.com/BryanSant/syre/internal/tray"
	"github.com/BryanSant/syre/internal/worker"
)

// syred tray-status reads the running daemon's link state: this machine's slots, heat
// and hub link, and nothing about the rest of the fleet (SYR-4X3J3).
func TestSpokeTraySnapshot(t *testing.T) {
	home := t.TempDir()
	if s := spokeTraySnapshot(home); s.Mode != tray.ModeSpoke || s.Error == "" {
		t.Fatalf("no syred: %+v", s)
	}
	rec := running.Self(running.KindSyred, home, nil)
	remove, err := running.Write(rec)
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	ls := worker.LinkStatus{
		WorkerID: "01890a5d-ac96-774b-bcce-b302099a8057", Name: "pi", PID: os.Getpid(),
		State: worker.LinkConnected, Transport: "outbound", Peer: "wss://desk.example:8420/ws/worker",
		Load: &worker.LinkLoad{Metrics: &protocol.WorkerMetrics{CPUPercent: 90}, Cores: 4, Active: 1, Max: 2},
	}
	raw, _ := json.Marshal(ls)
	if err := os.WriteFile(filepath.Join(running.RunDir(home), ls.WorkerID+".link.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s := spokeTraySnapshot(home)
	if !s.HubConnected || s.HubHost != "desk.example" || len(s.Machines) != 1 {
		t.Fatalf("snapshot %+v", s)
	}
	m := s.Machines[0]
	if m.Name != "pi" || m.Active != 1 || m.Max != 2 || m.HeatLevel != "heavy" || s.ActiveTotal != 1 {
		t.Fatalf("machine %+v", m)
	}
}
