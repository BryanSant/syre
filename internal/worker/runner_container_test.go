package worker

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/container"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// A task whose project names an image fails with a message saying why when this
// machine can't run containers, instead of running on the host unisolated.
func TestRunnerContainerTaskFailsClearlyWhereUnsupported(t *testing.T) {
	// No container setup installed (another test's daemon may have installed one).
	old := container.Default()
	container.SetDefault(nil)
	t.Cleanup(func() { container.SetDefault(old) })
	rec := newStatusRecorder()
	r := NewRunner(drivers.DefaultRegistry, false, nil, RunnerCallbacks{OnTaskStatus: rec.record}, nil)
	err := r.StartTask(context.Background(), protocol.TaskStartPayload{
		TaskID: "ctr-1", Agent: "mock", Workdir: t.TempDir(), Prompt: "EXIT=0",
		Container: &protocol.ContainerSpec{Image: "fedora:45"},
	})
	if err == nil {
		t.Fatal("container task started without container support")
	}
	want := "Linux only"
	if runtime.GOOS == "linux" {
		want = "no container support" // tests install no container setup
	}
	got := rec.snapshot()
	if len(got) != 1 || got[0].Status != protocol.TaskStatusFailed || !strings.Contains(got[0].Summary, want) {
		t.Fatalf("statuses = %+v, want one failed with %q", got, want)
	}
}
