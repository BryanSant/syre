package worker

import (
	"context"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// A task keeps only its latest telemetry events, however chatty its agent.
func TestRunnerKeepsBoundedTaskEvents(t *testing.T) {
	reg := drivers.NewRegistry()
	drv := &chattyDriver{n: 3 * maxTaskEvents}
	reg.Register(drv)
	done := make(chan struct{})
	r := NewRunner(reg, false, nil, RunnerCallbacks{OnTaskStatus: func(p protocol.TaskStatusPayload) {
		if p.Status == protocol.TaskStatusCompleted || p.Status == protocol.TaskStatusFailed {
			close(done)
		}
	}}, nil)
	if err := r.StartTask(context.Background(), protocol.TaskStartPayload{TaskID: "t-chatty", Agent: drv.Name(), Workdir: t.TempDir(), Mode: protocol.TaskModeOneshot}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("task did not end")
	}
	if got := drv.summarized.Load(); got != maxTaskEvents {
		t.Fatalf("the summary saw %d events, want the latest %d", got, maxTaskEvents)
	}
}

// chattyDriver emits n telemetry events, then records how many its summary is given.
type chattyDriver struct {
	n          int
	summarized atomic.Int64
}

func (*chattyDriver) Name() string           { return "chatty" }
func (*chattyDriver) Detect() (string, bool) { return "", true }
func (d *chattyDriver) BuildCommand(drivers.LaunchOptions) drivers.LaunchSpec {
	if runtime.GOOS == "windows" {
		return drivers.LaunchSpec{Binary: "cmd.exe", Args: []string{"/c", "ping -n 2 127.0.0.1 >NUL"}}
	}
	return drivers.LaunchSpec{Binary: "/bin/sh", Args: []string{"-c", "sleep 1"}}
}
func (d *chattyDriver) WatchTelemetry(ctx context.Context, _ drivers.WatchOptions, emit func(drivers.TelemetryEvent)) {
	for i := range d.n {
		emit(drivers.TelemetryEvent{Kind: "progress", Message: strconv.Itoa(i)})
	}
	<-ctx.Done()
}
func (d *chattyDriver) ExtractSummary(_ context.Context, o drivers.SummaryOptions) string {
	d.summarized.Store(int64(len(o.Events)))
	return ""
}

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
