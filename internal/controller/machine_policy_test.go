package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func setPolicy(t *testing.T, cs *chatServer, machine string, p protocol.MachinePolicy) {
	t.Helper()
	if code, raw := cs.api(t, http.MethodPut, "/api/workers/"+machine+"/policy", p); code != http.StatusOK {
		t.Fatalf("set policy: %d %s", code, raw)
	}
}

func TestMachinePolicyRESTAuditAndPush(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	fw := cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	fw.drain(protocol.MsgWorkerDirectives, 200*time.Millisecond) // the hello push

	want := protocol.MachinePolicy{MaxSessions: 2, ReserveRAMMB: 4096, AllowedWork: []string{protocol.WorkChat, protocol.WorkIssue},
		TimeZone: "America/Denver", QuietHours: []protocol.QuietWindow{{Start: "22:00", End: "07:00"}}}
	setPolicy(t, cs, "w1", want)

	// Stored, readable, and on the machine's view (what fleet_status shows).
	code, raw := cs.api(t, http.MethodGet, "/api/workers/w1/policy", nil)
	var got struct {
		Policy protocol.MachinePolicy `json:"policy"`
	}
	if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || got.Policy.MaxSessions != 2 || got.Policy.TimeZone != "America/Denver" {
		t.Fatalf("get: %d %s", code, raw)
	}
	w, _ := cs.st.GetWorker(ctx, "w1")
	if v := toWorkerView(w, 0, nil); v.Policy == nil || v.Policy.ReserveRAMMB != 4096 {
		t.Fatalf("worker view policy: %+v", v.Policy)
	}
	// Pushed to the daemon with the directives.
	payload, err := protocol.DecodePayload[protocol.WorkerDirectivesPayload](fw.expect(protocol.MsgWorkerDirectives, 3*time.Second))
	if err != nil || payload.Policy == nil || payload.Policy.MaxSessions != 2 || payload.Policy.ReserveRAMMB != 4096 {
		t.Fatalf("pushed: %+v %v", payload, err)
	}
	// Audited with before and after.
	audits, err := cs.st.ListAudit(ctx, store.AuditFilter{Action: AuditMachinePolicy, Limit: 10})
	if err != nil || len(audits) != 1 || audits[0].WorkerID != "w1" || !strings.Contains(audits[0].MetaJSON, `"after"`) ||
		!strings.Contains(audits[0].MetaJSON, "America/Denver") {
		t.Fatalf("audit: %+v %v", audits, err)
	}

	// Invalid policies are refused and change nothing.
	for _, bad := range []map[string]any{
		{"role": "server"},
		{"quiet_hours": []map[string]any{{"start": "22:00", "end": "07:00"}}}, // no time zone
		{"max_sessions": -1},
	} {
		if code, raw := cs.api(t, http.MethodPut, "/api/workers/w1/policy", bad); code != http.StatusBadRequest {
			t.Fatalf("bad policy %v: %d %s", bad, code, raw)
		}
	}
	// An empty policy clears it, and the daemon is told.
	setPolicy(t, cs, "w1", protocol.MachinePolicy{})
	if w, _ := cs.st.GetWorker(ctx, "w1"); w.PolicyJSON != "" {
		t.Fatalf("cleared policy stored as %q", w.PolicyJSON)
	}
	payload, _ = protocol.DecodePayload[protocol.WorkerDirectivesPayload](fw.expect(protocol.MsgWorkerDirectives, 3*time.Second))
	if payload.Policy != nil {
		t.Fatalf("cleared policy pushed as %+v", payload.Policy)
	}
	if code, _ := cs.api(t, http.MethodPut, "/api/workers/missing/policy", protocol.MachinePolicy{}); code != http.StatusNotFound {
		t.Fatalf("unknown machine: %d", code)
	}
}

func TestSchedulerRespectsMachinePolicy(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	info := testWorkerInfo("w1", "box")
	fw := cs.connectWorker(t, info, nil, "w1")

	// Control-only: nothing is placed there.
	setPolicy(t, cs, "w1", protocol.MachinePolicy{Role: protocol.MachineRoleControlOnly})
	createQueuedTask(t, cs.st, "t-a", fleetapi.WorkerSelector{}, false)
	createQueuedTask(t, cs.st, "t-b", fleetapi.WorkerSelector{}, false)
	cs.h.SchedulePending(ctx)
	if got := fw.drain(protocol.MsgTaskStart, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("control-only machine received %d tasks", len(got))
	}
	// Chats only: tasks still wait.
	setPolicy(t, cs, "w1", protocol.MachinePolicy{AllowedWork: []string{protocol.WorkChat}})
	cs.h.SchedulePending(ctx)
	if got := fw.drain(protocol.MsgTaskStart, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("chat-only machine received %d tasks", len(got))
	}

	// At most one session. A set_policy throttle with a higher cap (what the Orchestrator
	// can do over MCP) does not raise it: directives only tighten on top of the policy.
	setPolicy(t, cs, "w1", protocol.MachinePolicy{MaxSessions: 1})
	mustDirective(t, cs.h, directive.Input{Kind: store.DirectiveMachineThrottle, Target: "w1",
		Params: store.DirectiveParams{MaxConcurrency: intPtr(3)}})
	cs.h.SchedulePending(ctx)
	if got := fw.drain(protocol.MsgTaskStart, 500*time.Millisecond); len(got) != 1 {
		t.Fatalf("max_sessions 1 dispatched %d tasks", len(got))
	}

	// Pinned dispatch to a machine whose policy refuses it says why.
	setPolicy(t, cs, "w1", protocol.MachinePolicy{AllowedWork: []string{protocol.WorkIssue}})
	_, err := cs.svc.DispatchTask(userCtx(), fleetapi.DispatchRequest{WorkerSelector: fleetapi.WorkerSelector{WorkerID: "w1"}, Agent: "mock", RepoPath: "/repo", Prompt: "p"})
	var refused *errPolicyRefused
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "runs only issue work") {
		t.Fatalf("pinned dispatch: %v", err)
	}
}

func TestMachinePolicyMemoryAndLoad(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	upsertBox(t, th.st, "w1", "box")
	facts, _ := json.Marshal(protocol.MachineFacts{CPUCores: 8, SurvivalReserveMB: 800})
	w, _ := th.st.GetWorker(ctx, "w1")
	w.FactsJSON = string(facts)
	pol, _ := json.Marshal(protocol.MachinePolicy{ReserveRAMMB: 4000, ReserveCPU: 2})
	w.PolicyJSON = string(pol)

	th.h.mu.Lock()
	th.h.workerMetrics["w1"] = &protocol.WorkerMetrics{MemTotalMB: 16000, MemUsedMB: 12000, LoadAvg: 1}
	th.h.mu.Unlock()
	if v, _ := th.h.policyViolation(ctx, w, protocol.WorkTask, 0, "t", true); v == nil || !strings.Contains(v.Message, "4800 MB kept free") {
		t.Fatalf("4000 MB free under a 4800 MB floor: %+v", v)
	}
	th.h.mu.Lock()
	th.h.workerMetrics["w1"] = &protocol.WorkerMetrics{MemTotalMB: 16000, MemUsedMB: 8000, LoadAvg: 6.5}
	th.h.mu.Unlock()
	if v, _ := th.h.policyViolation(ctx, w, protocol.WorkTask, 0, "t", true); v == nil || !strings.Contains(v.Message, "cores for the user") {
		t.Fatalf("load average 6.5 of 8 cores with 2 reserved: %+v", v)
	}
	th.h.mu.Lock()
	th.h.workerMetrics["w1"] = &protocol.WorkerMetrics{MemTotalMB: 16000, MemUsedMB: 8000, LoadAvg: 3}
	th.h.mu.Unlock()
	if v, _ := th.h.policyViolation(ctx, w, protocol.WorkTask, 0, "t", true); v != nil {
		t.Fatalf("refused with room: %s", v.Message)
	}
}

func TestMachinePolicyWorkspaceRootsSyncAndValidation(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	fw := cs.connectWorker(t, testWorkerInfo("w1", "winbox"), nil, "w1")
	fw.drain(protocol.MsgWorkerDirectives, 200*time.Millisecond)

	// Valid per-machine workspace roots are persisted, readable, and pushed to the worker.
	want := protocol.MachinePolicy{WorkspaceRoots: []string{`D:\code`, "~/Projects"}}
	setPolicy(t, cs, "w1", want)

	code, raw := cs.api(t, http.MethodGet, "/api/workers/w1/policy", nil)
	var got struct {
		Policy protocol.MachinePolicy `json:"policy"`
	}
	if code != http.StatusOK || json.Unmarshal(raw, &got) != nil || len(got.Policy.WorkspaceRoots) != 2 || got.Policy.WorkspaceRoots[0] != `D:\code` {
		t.Fatalf("get workspace_roots: %d %s", code, raw)
	}
	payload, err := protocol.DecodePayload[protocol.WorkerDirectivesPayload](fw.expect(protocol.MsgWorkerDirectives, 3*time.Second))
	if err != nil || payload.Policy == nil || len(payload.Policy.WorkspaceRoots) != 2 || payload.Policy.WorkspaceRoots[0] != `D:\code` {
		t.Fatalf("pushed workspace_roots: %+v %v", payload, err)
	}

	// Unsafe workspace roots ($HOME, /, drive roots) are rejected with 400.
	for _, badRoot := range []string{"~", "/", `C:\`, "D:/", "~/../etc"} {
		code, raw := cs.api(t, http.MethodPut, "/api/workers/w1/policy", map[string]any{
			"workspace_roots": []string{badRoot},
		})
		if code != http.StatusBadRequest {
			t.Fatalf("bad workspace_root %q: expected 400, got %d %s", badRoot, code, raw)
		}
	}
}

func TestBuildChatOpenInteractiveAutoApproveWorkdir(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()
	addSubscription(t, cs.h, "claude", "claude", "Claude", time.Now().UTC())
	cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")

	sessAuto := store.ChatSession{
		ID: "c-auto", Backend: store.ChatBackendAgent, WorkerID: "w1", Agent: "claude", ApprovalMode: protocol.ApprovalModeAuto,
	}
	if err := cs.st.CreateChatSession(ctx, sessAuto); err != nil {
		t.Fatal(err)
	}
	openAuto, err := cs.h.buildChatOpen(ctx, sessAuto)
	if err != nil {
		t.Fatal(err)
	}
	if !openAuto.AutoApproveWorkdir {
		t.Fatalf("expected interactive Auto chat to enable AutoApproveWorkdir")
	}

	sessAsk := store.ChatSession{
		ID: "c-ask", Backend: store.ChatBackendAgent, WorkerID: "w1", Agent: "claude", ApprovalMode: "ask",
	}
	if err := cs.st.CreateChatSession(ctx, sessAsk); err != nil {
		t.Fatal(err)
	}
	openAsk, err := cs.h.buildChatOpen(ctx, sessAsk)
	if err != nil {
		t.Fatal(err)
	}
	if openAsk.AutoApproveWorkdir {
		t.Fatalf("expected interactive Ask chat to keep AutoApproveWorkdir=false")
	}
}

// The placement gate classes a dispatch by the issue it works, read from its title and
// prompt when the request names none, as the scope, the task and the daemon do.
func TestPinnedDispatchGateClassesTheDetectedIssue(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	setPolicy(t, cs, "w1", protocol.MachinePolicy{AllowedWork: []string{protocol.WorkTask}})
	_, err := cs.svc.DispatchTask(userCtx(), fleetapi.DispatchRequest{
		WorkerSelector: fleetapi.WorkerSelector{WorkerID: "w1"}, Agent: "mock", RepoPath: "/repo",
		Prompt: "Work on SYR-ABCDE",
	})
	var refused *errPolicyRefused
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "runs only task work") {
		t.Fatalf("pinned dispatch of SYR-ABCDE's work: %v", err)
	}
}
