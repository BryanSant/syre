package worker

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

// capturingDriver records LaunchOptions and then fails to launch.
type capturingDriver struct {
	missingBinaryDriver
	mu   sync.Mutex
	opts []drivers.LaunchOptions
}

func (d *capturingDriver) Name() string { return "claude" }
func (d *capturingDriver) BuildCommand(o drivers.LaunchOptions) drivers.LaunchSpec {
	d.mu.Lock()
	d.opts = append(d.opts, o)
	d.mu.Unlock()
	return d.missingBinaryDriver.BuildCommand(o)
}

// A run's subscription comes from the hub's lease; its account, approval mode and effort
// reach the driver.
func TestRunnerAppliesLeaseApprovalAndEffort(t *testing.T) {
	drv := &capturingDriver{}
	reg := drivers.NewRegistry()
	reg.Register(drv)
	r := NewRunner(reg, false, nil, RunnerCallbacks{OnTaskStatus: newStatusRecorder().record}, nil)

	_ = r.StartTask(context.Background(), protocol.TaskStartPayload{
		TaskID: "t-acct", Agent: "claude", Workdir: t.TempDir(), AccountID: "cred_2", ApprovalMode: "acceptEdits", Effort: "high",
		CredentialLease: &protocol.CredentialLease{SubscriptionID: "cred_2", Provider: "mock", EnvVars: map[string]string{"SYRE_MOCK_ACCOUNT": "two"}},
	})
	drv.mu.Lock()
	got := drv.opts
	drv.mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("BuildCommand calls = %d", len(got))
	}
	o := got[0]
	if o.AccountID != "cred_2" || o.ApprovalMode != "acceptEdits" || o.Effort != "high" {
		t.Fatalf("launch options = %+v", o)
	}
	if !slices.Contains(o.Env, "SYRE_MOCK_ACCOUNT=two") {
		t.Fatalf("lease env not applied: %v", o.Env)
	}
}

func TestSandboxedRunnerRefusesFullAccessApprovalMode(t *testing.T) {
	drv := &capturingDriver{}
	reg := drivers.NewRegistry()
	reg.Register(drv)
	rec := newStatusRecorder()
	r := NewRunner(reg, true, nil, RunnerCallbacks{OnTaskStatus: rec.record}, nil)
	err := r.StartTask(context.Background(), protocol.TaskStartPayload{
		TaskID: "t-yolo", Agent: "claude", Workdir: t.TempDir(), PermissionMode: protocol.PermissionSandboxed, ApprovalMode: protocol.ApprovalModeFullAccess,
	})
	if err == nil || len(drv.opts) != 0 {
		t.Fatalf("sandboxed worker launched a full-access approval mode (err=%v)", err)
	}
}
