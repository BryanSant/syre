package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/container"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// tempFileDriver is a claude driver whose launch spec names a private temp file to
// remove when the task ends, and whose binary does not exist.
type tempFileDriver struct {
	missingBinaryDriver
	file string
}

func (d *tempFileDriver) Name() string { return "claude" }
func (d *tempFileDriver) BuildCommand(o drivers.LaunchOptions) drivers.LaunchSpec {
	spec := d.missingBinaryDriver.BuildCommand(o)
	spec.Env = o.Env
	spec.CleanupFiles = []string{d.file}
	return spec
}

// A task that fails after its credential slot and the driver's temp files exist leaves
// neither behind, whether the container or the process fails to start.
func TestRunnerSetupFailureRemovesSlotAndTempFiles(t *testing.T) {
	old := container.Default()
	container.SetDefault(nil)
	t.Cleanup(func() { container.SetDefault(old) })

	for _, tc := range []struct {
		name      string
		container *protocol.ContainerSpec
	}{
		{name: "container", container: &protocol.ContainerSpec{Image: "fedora:45"}},
		{name: "launch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scratchDir := ownScratch(t)
			parent, _ := filepath.EvalSymlinks(t.TempDir())
			workdir := filepath.Join(parent, "repo")
			if err := os.MkdirAll(workdir, 0o755); err != nil {
				t.Fatal(err)
			}
			tmp := filepath.Join(parent, "mcp.json")
			if err := os.WriteFile(tmp, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			reg := drivers.NewRegistry()
			reg.Register(&tempFileDriver{file: tmp})
			rec := newStatusRecorder()
			r := NewRunner(reg, false, nil, RunnerCallbacks{OnTaskStatus: rec.record}, nil)

			err := r.StartTask(context.Background(), protocol.TaskStartPayload{
				TaskID: "t-fail", Agent: "claude", Workdir: workdir, Mode: protocol.TaskModeOneshot,
				Container: tc.container,
				CredentialLease: &protocol.CredentialLease{
					SubscriptionID: "cred_1", Provider: "claude",
					Files: map[string][]byte{".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"tok"}}`)},
				},
			})
			if err == nil {
				t.Fatal("task started")
			}
			if got := rec.snapshot(); len(got) != 1 || got[0].Status != protocol.TaskStatusFailed {
				t.Fatalf("statuses = %+v, want one failed", got)
			}
			if slots, _ := filepath.Glob(filepath.Join(scratchDir, ".syre-auth-t-fail-*")); len(slots) > 0 {
				t.Errorf("credential slot dir left behind: %v", slots)
			}
			if _, err := os.Stat(tmp); !os.IsNotExist(err) {
				t.Errorf("driver temp file left behind (stat err %v)", err)
			}
		})
	}
}
