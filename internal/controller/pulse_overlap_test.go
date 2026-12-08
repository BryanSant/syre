package controller

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

// pulseListStore holds a pulse delivery's listing of the undelivered triggers until a
// second delivery lists too (or a short wait passes), and records how many triggers
// each delivery was handed. Without anything serializing deliveries, two that overlap
// both read the cursor before either moves it.
type pulseListStore struct {
	store.Store
	mu      sync.Mutex
	waiting int
	both    chan struct{}
	handed  []int
}

func (s *pulseListStore) ListFleetEvents(ctx context.Context, f store.FleetEventFilter) ([]store.FleetEvent, error) {
	if f.Kind != store.EventKindPulse || f.Limit != 200 {
		return s.Store.ListFleetEvents(ctx, f)
	}
	s.mu.Lock()
	s.waiting++
	if s.waiting == 2 {
		close(s.both)
	}
	s.mu.Unlock()
	select {
	case <-s.both:
	case <-time.After(300 * time.Millisecond):
	}
	evs, err := s.Store.ListFleetEvents(ctx, f)
	s.mu.Lock()
	s.handed = append(s.handed, len(evs))
	s.mu.Unlock()
	return evs, err
}

// Two pulse deliveries that overlap (a trigger recorded just as the debounce of the
// previous ones ran out, and a first delivery slower than the debounce) send each
// trigger once: the second finds nothing left. An external MCP orchestrator got the
// same pulse twice otherwise.
func TestOverlappingPulseDeliveriesSendEachTriggerOnce(t *testing.T) {
	t.Parallel()
	st, err := sqlitetest.Open(context.Background(), filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	bs := &pulseListStore{Store: st, both: make(chan struct{})}
	h := NewHub(bs, nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
		_ = st.Close()
	})
	h.PulseDebounce = time.Hour // the test delivers by hand
	ctx := context.Background()
	h.recordPulseTrigger(ctx, pulseTriggerMeta{Kind: protocol.PulseTriggerBoardIdle, ProjectID: "p1", ProjectName: "P", ProjectLevel: true}, "", "", "")

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { h.deliverPulses(ctx) })
	}
	wg.Wait()

	bs.mu.Lock()
	defer bs.mu.Unlock()
	total := 0
	for _, n := range bs.handed {
		total += n
	}
	if len(bs.handed) != 2 || total != 1 {
		t.Fatalf("the one trigger was handed to deliveries %v times in total (per delivery: %v), want once", total, bs.handed)
	}
}
