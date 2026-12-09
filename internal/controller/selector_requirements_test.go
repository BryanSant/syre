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

// Work whose requirements no machine meets is never placed (SYR-FSQP8).
func TestRequirementMismatchIsNeverPlaced(t *testing.T) {
	t.Parallel()
	facts := func(f protocol.MachineFacts) string { raw, _ := json.Marshal(f); return string(raw) }
	workers := []store.Worker{
		{ID: "mac", OS: "darwin", Arch: "arm64", Status: store.WorkerOnline, Agents: []string{"mock"},
			FactsJSON: facts(protocol.MachineFacts{RAMTotalMB: 16384, GPUs: []protocol.GPU{{Vendor: "apple", Model: "Apple M4", VRAMMB: 16384, Unified: true}},
				Tools: map[string]string{"xcode": "26.1"}})},
		{ID: "amd", OS: "linux", Arch: "amd64", Status: store.WorkerOnline, Agents: []string{"mock"},
			FactsJSON: facts(protocol.MachineFacts{RAMTotalMB: 32768, GPUs: []protocol.GPU{
				{Vendor: "amd", Model: "Radeon RX 9060 XT", VRAMMB: 8144}, {Vendor: "amd", Model: "Radeon 610M", VRAMMB: 512, Integrated: true}}})},
		{ID: "igpu", OS: "linux", Arch: "amd64", Status: store.WorkerOnline, Agents: []string{"mock"},
			FactsJSON: facts(protocol.MachineFacts{RAMTotalMB: 16384, GPUs: []protocol.GPU{{Vendor: "intel", VRAMMB: 256, Integrated: true}}})},
	}
	pick := func(r fleetapi.WorkRequirements) string {
		var sel fleetapi.WorkerSelector
		r.Apply(&sel)
		w, ok := SelectWorker(workers, nil, sel, "mock", "")
		if !ok {
			return "-"
		}
		return w.ID
	}
	for _, c := range []struct {
		name string
		r    fleetapi.WorkRequirements
		want string // "-": never placed; "*": any machine
	}{
		{"arm64", fleetapi.WorkRequirements{Arch: "arm64"}, "mac"},
		{"riscv", fleetapi.WorkRequirements{Arch: "riscv64"}, "-"},
		{"windows", fleetapi.WorkRequirements{OS: "windows"}, "-"},
		{"a gpu (an iGPU doesn't count)", fleetapi.WorkRequirements{GPU: true}, "*gpu"},
		{"nvidia", fleetapi.WorkRequirements{GPU: true, GPUVendor: "nvidia"}, "-"},
		{"amd", fleetapi.WorkRequirements{GPUVendor: "AMD"}, "amd"},
		{"12 GB of VRAM", fleetapi.WorkRequirements{MinVRAMGB: 12}, "mac"},
		{"32 GB of VRAM", fleetapi.WorkRequirements{MinVRAMGB: 32}, "-"},
		{"xcode 26", fleetapi.WorkRequirements{Tools: map[string]string{"xcode": "26"}}, "mac"},
		{"cuda", fleetapi.WorkRequirements{Tools: map[string]string{"cuda": ""}}, "-"},
		{"48 GB of RAM", fleetapi.WorkRequirements{MinRAMGB: 48}, "-"},
	} {
		got := pick(c.r)
		switch {
		case c.want == "*gpu":
			if got != "mac" && got != "amd" {
				t.Errorf("%s: placed on %s", c.name, got)
			}
		case got != c.want:
			t.Errorf("%s: placed on %s, want %s", c.name, got, c.want)
		}
	}
}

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
