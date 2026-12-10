package worker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/scratch"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

type envCaptureDriver struct {
	missingBinaryDriver
	name string
	got  chan []string
}

func (d *envCaptureDriver) Name() string { return d.name }
func (d *envCaptureDriver) BuildCommand(opts drivers.LaunchOptions) drivers.LaunchSpec {
	d.got <- append([]string(nil), opts.Env...)
	if runtime.GOOS == "windows" {
		return drivers.LaunchSpec{Binary: "cmd.exe", Args: []string{"/c", "echo ok"}, Env: opts.Env}
	}
	return drivers.LaunchSpec{
		Binary: "/bin/sh",
		Args:   []string{"-c", "echo ok"},
		Env:    opts.Env,
	}
}

func TestRunnerMaterializesAndCleansCredentialLease(t *testing.T) {
	scratchDir := ownScratch(t)
	reg := drivers.NewRegistry()
	drv := &envCaptureDriver{name: "claude", got: make(chan []string, 1)}
	reg.Register(drv)

	doneCh := make(chan protocol.TaskStatusPayload, 4)
	r := NewRunner(reg, false, nil, RunnerCallbacks{
		OnTaskStatus: func(p protocol.TaskStatusPayload) {
			if p.Status == protocol.TaskStatusCompleted || p.Status == protocol.TaskStatusFailed {
				doneCh <- p
			}
		},
	}, nil)

	parent, _ := filepath.EvalSymlinks(t.TempDir())
	workdir := filepath.Join(parent, "repo")
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}

	err := r.StartTask(context.Background(), protocol.TaskStartPayload{
		TaskID:  "t-lease-1",
		Agent:   "claude",
		Workdir: workdir,
		Mode:    protocol.TaskModeOneshot,
		CredentialLease: &protocol.CredentialLease{
			SubscriptionID:   "cred_1",
			SubscriptionName: "claude-work",
			Provider:         "claude",
			Files: map[string][]byte{
				".credentials.json": []byte(`{"claudeAiOauth":{"accessToken":"secret-tok"}}`),
			},
		},
	})
	if err != nil {
		t.Fatalf("StartTask: %v", err)
	}

	var env []string
	select {
	case env = <-drv.got:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for BuildCommand")
	}

	// The slot is in this syred's scratch directory, which no other syred sharing the
	// state directory sweeps.
	slotDir := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "CLAUDE_CONFIG_DIR="); ok && filepath.Base(v) == "claude" {
			slotDir = filepath.Dir(v)
		}
	}
	if filepath.Dir(slotDir) != scratchDir || !strings.HasPrefix(filepath.Base(slotDir), ".syre-auth-t-lease-1-") {
		t.Fatalf("CLAUDE_CONFIG_DIR's slot = %q, want a .syre-auth-t-lease-1-* directory in %s (env %v)", slotDir, scratchDir, env)
	}

	select {
	case st := <-doneCh:
		if st.Status != protocol.TaskStatusCompleted {
			t.Fatalf("task status = %q (%s), want completed", st.Status, st.Summary)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for task completion")
	}

	// Wait briefly for superviseTask's defer cleanup to finish.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(slotDir); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(slotDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral slot dir %s to be cleaned up after task exit", slotDir)
	}
}

// ownScratch makes a directory of the test's own syred's scratch directory, as syred's
// start does, until the test ends.
func ownScratch(t *testing.T) string {
	t.Helper()
	if _, err := scratch.Own(filepath.Join(t.TempDir(), "tmp", "m-test")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scratch.Release() })
	return scratch.Dir()
}
