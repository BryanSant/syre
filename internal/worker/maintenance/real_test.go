//go:build !windows

package maintenance

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/hublink"
)

// TestDriftWithTheRealRunner runs a drift check's (unprivileged) checks with the runbook
// applier's real runner: /bin/sh in a private directory that is removed after.
func TestDriftWithTheRealRunner(t *testing.T) {
	root := t.TempDir()
	m := NewModule(new(hublink.Registry), &sender{}, Config{Root: root}, nil)
	res := m.Measure(context.Background(), protocol.MaintenanceCheck{RunID: "r1", Kind: protocol.MaintenanceDrift, Drift: &protocol.DriftProbe{
		Steps: []protocol.RunbookStep{{Kind: protocol.RunbookStepScript, Name: "holds", Check: "test -d \"$SYRE_RUNBOOK_DIR\""}, {Kind: protocol.RunbookStepScript, Name: "drifted", Check: "echo gone; exit 3"}}}})
	if res.Error != "" || res.Measure.Drift == nil {
		t.Fatalf("drift = %+v", res)
	}
	st := res.Measure.Drift.Steps
	if st[0].Outcome != protocol.RunbookStepSatisfied || st[1].Outcome != protocol.RunbookStepFailed || st[1].Exit != 3 || st[1].Tail != "gone\n" {
		t.Fatalf("steps = %+v", st)
	}
	if res := m.Measure(context.Background(), protocol.MaintenanceCheck{RunID: "r2", Kind: protocol.MaintenanceDisk,
		Disk: &protocol.DiskProbe{Path: root}}); res.Error != "" || res.Measure.Disk.TotalBytes == 0 {
		t.Fatalf("real disk = %+v", res)
	}
}
