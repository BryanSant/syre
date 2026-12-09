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

	wantDir := filepath.Join(parent, ".syre-auth-t-lease-1", "claude")
	found := false
	for _, kv := range env {
		if kv == "CLAUDE_CONFIG_DIR="+wantDir {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected CLAUDE_CONFIG_DIR=%s in env %v", wantDir, env)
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
	slotDir := filepath.Join(parent, ".syre-auth-t-lease-1")
	for time.Now().Before(deadline) {
		if _, err := os.Stat(slotDir); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(slotDir); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral slot dir %s to be cleaned up after task exit (still exists: %v)", slotDir, strings.TrimSpace(slotDir))
	}
}
