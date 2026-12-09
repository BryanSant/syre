package controller

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// An issue's gpu hint is a requirement.
func TestIssueGPUHintIsRequired(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	sel := th.h.issueWorkerSelector(t.Context(), store.Issue{Hints: store.IssueHints{GPU: true}})
	if !sel.GPU {
		t.Fatalf("selector: %+v", sel)
	}
}

// An interactive machine in use holds the scheduler's and the Orchestrator's work, not the user's.
func TestInteractiveRoleGatesAutomaticWorkOnly(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := t.Context()
	upsertBox(t, th.st, "w1", "desk")
	pol, _ := json.Marshal(protocol.MachinePolicy{Role: protocol.MachineRoleInteractive})
	if err := th.st.SetWorkerPolicy(ctx, "w1", string(pol)); err != nil {
		t.Fatal(err)
	}
	w, _ := th.st.GetWorker(ctx, "w1")
	idle := int64(20)
	th.h.mu.Lock()
	th.h.workerMetrics["w1"] = &protocol.WorkerMetrics{MemTotalMB: 16384, MemUsedMB: 4000, Load: &protocol.MachineLoad{UserIdleS: &idle}}
	th.h.mu.Unlock()
	if v, _ := th.h.policyViolation(ctx, w, protocol.WorkIssue, 0, "t", true); v == nil {
		t.Fatal("an issue run was admitted while the user types")
	}
	if v, _ := th.h.policyViolation(orchestratorCtx("orch"), w, protocol.WorkTask, 0, "t", cause.IsAutomatic(cause.From(orchestratorCtx("orch")))); v == nil {
		t.Fatal("the orchestrator's task was admitted while the user types")
	}
	if v, _ := th.h.policyViolation(userCtx(), w, protocol.WorkTask, 0, "t", cause.IsAutomatic(cause.From(userCtx()))); v != nil {
		t.Fatalf("the user's own task was held: %v", v)
	}
}

// Dispatch ranks machines with the placement scorer: work known to peak at 8 GB goes
// to the machine with room for it, though the other has more free capacity (SYR-YCQQ1).
func TestDispatchPlacesKnownWorkWhereItFits(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := t.Context()
	small := testWorkerInfo("w-a-small", "small")
	big := testWorkerInfo("w-z-big", "big")
	// big connects first: every tie-break (seen last, id) favours small.
	th.connectWorker(t, big, nil, "w-z-big")
	time.Sleep(10 * time.Millisecond)
	th.connectWorker(t, small, nil, "w-a-small")
	th.h.mu.Lock()
	th.h.workerMetrics["w-a-small"] = &protocol.WorkerMetrics{MemTotalMB: 8192, MemUsedMB: 4096}
	th.h.workerMetrics["w-z-big"] = &protocol.WorkerMetrics{MemTotalMB: 65536, MemUsedMB: 8192}
	th.h.mu.Unlock()
	key := "default/adhoc/train/ml-train"
	if err := th.st.UpsertWorkProfile(ctx, store.WorkProfile{WorkKey: key, MachineClass: "linux/amd64", Runs: 4, PeakRSSMaxMB: 8000}); err != nil {
		t.Fatal(err)
	}
	res, err := th.svc.DispatchTask(userCtx(), fleetapi.DispatchRequest{Agent: "mock", RepoPath: "/src/train", Prompt: "train", WorkKey: key})
	if err != nil {
		t.Fatal(err)
	}
	if res.WorkerID != "w-z-big" {
		t.Fatalf("placed on %q, want w-z-big", res.WorkerID)
	}
}
