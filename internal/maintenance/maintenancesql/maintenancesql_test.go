package maintenancesql_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/events/eventsql"
	"github.com/BryanSant/syre/internal/maintenance"
	"github.com/BryanSant/syre/internal/maintenance/maintenancesql"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store/sqlite"
)

// A tick starts or defers a run only over the version it read the schedule at: an edit
// in between that leaves next_due_at (and updated_at, in one clock tick) as the tick
// read them still refuses it, and so does a second start from the same read.
func TestStartRunFromAStaleReadIsRefused(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st := maintenancesql.New(db.DB(), eventsql.New(db.DB()))

	tick := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	created, err := st.CreateSchedule(ctx, maintenance.Schedule{ProjectID: "proj-1", Kind: protocol.MaintenanceDisk, MachineID: "m-vps",
		Subject: "/", IntervalMS: time.Hour.Milliseconds(), Enabled: true, NextDue: tick, CreatedBy: "test", CreatedAt: tick, UpdatedAt: tick})
	if err != nil {
		t.Fatal(err)
	}
	read, err := st.GetSchedule(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	run := maintenance.Result{ScheduleID: read.ID, ProjectID: read.ProjectID, Kind: read.Kind, MachineID: read.MachineID,
		State: maintenance.RunPending, CreatedAt: tick}

	edited := read
	edited.MachineID = "m-db"
	if err := st.UpdateSchedule(ctx, edited); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.StartRun(ctx, run, read.ID, read.Version, tick.Add(time.Hour)); err != nil || ok {
		t.Fatalf("StartRun from a read before an edit = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := st.Defer(ctx, read.ID, read.Version, tick.Add(time.Hour)); err != nil || ok {
		t.Fatalf("Defer from a read before an edit = (%v, %v), want (false, nil)", ok, err)
	}

	read, err = st.GetSchedule(ctx, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.StartRun(ctx, run, read.ID, read.Version, tick.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("StartRun = (%v, %v), want (true, nil)", ok, err)
	}
	if _, ok, err := st.StartRun(ctx, run, read.ID, read.Version, tick.Add(time.Hour)); err != nil || ok {
		t.Fatalf("a second StartRun from the same read = (%v, %v), want (false, nil)", ok, err)
	}
	pending, err := st.Pending(ctx, read.ID, "")
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending runs = %d (%v), want 1", len(pending), err)
	}
}
