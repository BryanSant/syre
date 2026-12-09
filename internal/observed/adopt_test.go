package observed

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

// shutDown is a hub lifetime that has ended: it starts no work.
type shutDown struct{}

func (shutDown) Go(func(context.Context)) bool { return false }

// An "Adopt when idle" armed after the hub began shutting down is not left armed: its
// poll loop never started, so nothing would ever finish or clear it.
func TestArmPendingAdoptAtShutdownLeavesNoWatch(t *testing.T) {
	t.Parallel()
	s, _, st, _ := newTestService(t)
	s.d.Background = shutDown{}
	tk, _ := st.GetTask(context.Background(), "t1")
	if s.armPendingAdopt(tk, store.Cause{}) {
		t.Fatal("armed a watch whose poll loop did not start")
	}
	if got := s.PendingAdopts(); len(got) != 0 {
		t.Fatalf("pending adopts = %v, want none", got)
	}
}
