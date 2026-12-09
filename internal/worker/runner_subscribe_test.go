package worker

import (
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// Output the PTY produces while a subscribe is taking its snapshot is in the snapshot
// or in the live stream, never lost between the two.
func TestSubscribePtyLosesNoOutputBetweenSnapshotAndStream(t *testing.T) {
	const chunk = "between\n"
	var (
		mu     sync.Mutex
		frames []byte
		live   []string
		r      *Runner
		rt     = &runningTask{id: "t-sub", ring: NewRingBuffer(DefaultRingBufferSize)}
		wrote  = make(chan struct{})
	)
	r = NewRunner(drivers.NewRegistry(), false, nil, RunnerCallbacks{
		OnPtyFrame: func(ft byte, _ string, data []byte) {
			mu.Lock()
			frames = append(frames, ft)
			if ft == protocol.FramePtyData {
				live = append(live, string(data))
			}
			mu.Unlock()
			if ft != protocol.FramePtySnapshotLines {
				return
			}
			// The PTY produces output right after the snapshot was taken.
			go func() {
				defer close(wrote)
				ls := lineSplitter{max: maxTelemetryLine}
				r.forwardPtyOutput(rt, []byte(chunk), &ls, func(string) {})
			}()
			select {
			case <-wrote:
			case <-time.After(100 * time.Millisecond):
			}
		},
	}, nil)
	r.mu.Lock()
	r.tasks[rt.id] = rt
	r.mu.Unlock()

	if !r.SubscribePty(rt.id) {
		t.Fatal("subscribe refused")
	}
	<-wrote
	mu.Lock()
	defer mu.Unlock()
	if len(live) != 1 || live[0] != chunk {
		t.Fatalf("live data after the snapshot = %q (frames %v), want %q", live, frames, chunk)
	}
}
