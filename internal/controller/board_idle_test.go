package controller

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// idleGateStore holds the first board-idle check at its first board query (it has read
// the project, playing, by then) until release closes or a short wait passes.
type idleGateStore struct {
	store.Store
	first   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (s *idleGateStore) ListDispatchableIssues(ctx context.Context, projectID string, limit int) ([]store.Issue, error) {
	if s.first.CompareAndSwap(false, true) {
		close(s.entered)
		select {
		case <-s.release:
		case <-time.After(400 * time.Millisecond):
		}
	}
	return s.Store.ListDispatchableIssues(ctx, projectID, limit)
}

// boardIdleRig is a hub with one playing autopilot project whose board is idle.
func boardIdleRig(t *testing.T, wrap func(store.Store) store.Store) (*Hub, store.Store, store.Project) {
	t.Helper()
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	var hs store.Store = st
	if wrap != nil {
		hs = wrap(st)
	}
	h := NewHub(hs, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
		_ = st.Close()
	})
	h.PulseDebounce = time.Hour // no delivery during the test
	ctx := context.Background()
	if err := st.CreateProject(ctx, store.Project{Name: "Idle board", Autopilot: true}); err != nil {
		t.Fatal(err)
	}
	projs, _ := st.ListProjects(ctx)
	return h, st, projs[len(projs)-1]
}

// boardIdleCounts returns the board_idle pulse triggers and autopilot-finished audit
// rows recorded.
func boardIdleCounts(t *testing.T, st store.Store) (pulses, finishes int) {
	t.Helper()
	ctx := context.Background()
	evs, err := st.ListFleetEvents(ctx, store.FleetEventFilter{Kind: store.EventKindPulse, Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Action == string(protocol.PulseTriggerBoardIdle) {
			pulses++
		}
	}
	rows, err := st.ListAudit(ctx, store.AuditFilter{Action: audit.AutopilotFinish, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return pulses, len(rows)
}

// A board-idle check that read the project while Play was on, and is still looking at
// the board when another check finishes the project and a third runs after that, does
// not finish it a second time: one final pulse, one audit row.
func TestBoardIdleFinishesAProjectOnceWhenChecksInterleave(t *testing.T) {
	t.Parallel()
	gate := &idleGateStore{entered: make(chan struct{}), release: make(chan struct{})}
	h, st, proj := boardIdleRig(t, func(s store.Store) store.Store { gate.Store = s; return gate })
	ctx := context.Background()

	slow := make(chan struct{})
	go func() { defer close(slow); h.checkProjectBoardIdle(ctx, proj.ID) }()
	<-gate.entered
	others := make(chan struct{})
	go func() {
		defer close(others)
		h.checkProjectBoardIdle(ctx, proj.ID) // finishes the project, if it gets to run now
		h.checkProjectBoardIdle(ctx, proj.ID) // sees Play off
		close(gate.release)
	}()
	<-slow
	<-others

	if pulses, finishes := boardIdleCounts(t, st); pulses != 1 || finishes != 1 {
		t.Fatalf("%d board_idle pulses and %d autopilot-finished audit rows, want one of each", pulses, finishes)
	}
	if p, _ := st.GetProject(ctx, proj.ID); p.Autopilot {
		t.Fatal("Play is still on")
	}
}

// Many checks at once finish the project once.
func TestBoardIdleFinishesAProjectOnceUnderConcurrency(t *testing.T) {
	t.Parallel()
	h, st, proj := boardIdleRig(t, nil)
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() { h.checkProjectBoardIdle(ctx, proj.ID) })
	}
	wg.Wait()
	if pulses, finishes := boardIdleCounts(t, st); pulses != 1 || finishes != 1 {
		t.Fatalf("%d board_idle pulses and %d autopilot-finished audit rows, want one of each", pulses, finishes)
	}

	// Play turned on again over a board that is still idle finishes again, once.
	if _, err := h.SetProjectAutopilot(audit.WithActor(ctx, "tester", audit.SourceREST), proj.ID, true); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		wg.Go(func() { h.checkProjectBoardIdle(ctx, proj.ID) })
	}
	wg.Wait()
	if pulses, finishes := boardIdleCounts(t, st); pulses != 2 || finishes != 2 {
		t.Fatalf("after Play again: %d board_idle pulses and %d audit rows, want two of each", pulses, finishes)
	}
}
