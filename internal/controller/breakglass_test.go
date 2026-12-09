package controller

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/cause"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// A machine whose policy refuses tasks; an orchestrator asks to suspend the rule.
func breakGlassSetup(t *testing.T) (*chatServer, *fakeWorker) {
	t.Helper()
	cs := newChatServer(t)
	info := testWorkerInfo("w1", "box")
	fw := cs.connectWorker(t, info, nil, "w1")
	setPolicy(t, cs, "w1", protocol.MachinePolicy{AllowedWork: []string{protocol.WorkChat}})
	fw.drain(protocol.MsgWorkerDirectives, 300*time.Millisecond)
	return cs, fw
}

func requestPolicyOverride(t *testing.T, cs *chatServer, minutes int) store.Override {
	t.Helper()
	o, err := cs.h.createOverride(orchestratorCtx("c-orchestrator"), "c-orchestrator", fleetapi.RequestOverrideInput{
		Scope: store.OverrideScopePolicy, Target: "box", Rules: []string{"allowed_work"},
		DurationMinutes: minutes, Reason: "the release build must run on box tonight",
	})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestPolicyOverrideNeedsApprovalAndExpires(t *testing.T) {
	t.Parallel()
	cs, fw := breakGlassSetup(t)
	ctx := context.Background()

	// Requested, not approved: the rule still holds.
	o := requestPolicyOverride(t, cs, 30)
	if o.Status != store.OverridePending || !strings.Contains(o.Consequences, "allowed_work") {
		t.Fatalf("request: %+v", o)
	}
	createQueuedTask(t, cs.st, "t-bg", fleetapi.WorkerSelector{}, false)
	cs.h.SchedulePending(ctx)
	if got := fw.drain(protocol.MsgTaskStart, 300*time.Millisecond); len(got) != 0 {
		t.Fatal("dispatched before the user approved the override")
	}
	// The orchestrator cannot decide it.
	if _, err := cs.h.decideOverride(orchestratorCtx("c-orchestrator"), o.ID, true, ""); err == nil {
		t.Fatal("the orchestrator approved its own override")
	}
	if cs.h.overrideSelfApprove(ctx) {
		t.Fatal("self-approval on")
	}

	// The user approves: the hub places the task and the daemon is told the lift.
	if _, err := cs.h.decideOverride(userCtx(), o.ID, true, "ok for tonight"); err != nil {
		t.Fatal(err)
	}
	payload, err := protocol.DecodePayload[protocol.WorkerDirectivesPayload](fw.expect(protocol.MsgWorkerDirectives, 3*time.Second))
	if err != nil || len(payload.PolicyLifts) != 1 || payload.PolicyLifts[0].Rules[0] != "allowed_work" || payload.PolicyLifts[0].OverrideSID != o.SID {
		t.Fatalf("lift pushed: %+v %v", payload, err)
	}
	cs.h.SchedulePending(ctx)
	expectTaskStarts(t, fw, "t-bg")
	if cur, _ := cs.st.GetOverride(ctx, o.ID); cur.UseCount != 1 {
		t.Fatalf("use count %d", cur.UseCount)
	}

	// Past its end the rule applies again, before and after the expiry pass.
	after := time.Now().Add(31 * time.Minute)
	cs.h.setDirectiveClock(func() time.Time { return after })
	createQueuedTask(t, cs.st, "t-late", fleetapi.WorkerSelector{}, false)
	cs.h.SchedulePending(ctx)
	if got := fw.drain(protocol.MsgTaskStart, 300*time.Millisecond); len(got) != 0 {
		t.Fatal("dispatched after the override's end")
	}
	cs.h.expireOverrides(ctx, after)
	if cur, _ := cs.st.GetOverride(ctx, o.ID); cur.Status != store.OverrideExpired {
		t.Fatalf("status %s", cur.Status)
	}
	payload, _ = protocol.DecodePayload[protocol.WorkerDirectivesPayload](fw.expect(protocol.MsgWorkerDirectives, 3*time.Second))
	if len(payload.PolicyLifts) != 0 {
		t.Fatalf("lift still pushed after expiry: %+v", payload.PolicyLifts)
	}

	// The report: the rule blocked work, an override followed, was approved and used.
	code, raw := cs.api(t, http.MethodGet, "/api/policy/report?days=7", nil)
	if code != http.StatusOK {
		t.Fatalf("report: %d %s", code, raw)
	}
	rep, err := cs.h.policyReport(ctx, time.Now().Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var row *PolicyReportRow
	for i := range rep.Rows {
		if rep.Rows[i].Rule == "allowed_work" && rep.Rows[i].WorkerID == "w1" {
			row = &rep.Rows[i]
		}
	}
	if row == nil || row.Blocks < 2 || row.Requested != 1 || row.Approved != 1 || row.Used != 1 || !row.Followed {
		t.Fatalf("report row: %+v (all %+v)", row, rep.Rows)
	}
	if rep.Totals.Requested != 1 || len(rep.Overrides) != 1 || rep.Overrides[0].Reason == "" {
		t.Fatalf("report totals: %+v", rep.Totals)
	}
}

func TestOverrideSelfApproveSetting(t *testing.T) {
	t.Parallel()
	cs, fw := breakGlassSetup(t)
	ctx := context.Background()
	if code, raw := cs.api(t, http.MethodPut, "/api/settings", map[string]any{"override_self_approve": true}); code != http.StatusOK {
		t.Fatalf("settings: %d %s", code, raw)
	}
	o := requestPolicyOverride(t, cs, 10)
	if o.Status != store.OverrideApproved || !strings.Contains(o.DecidedBy, "orchestrator") {
		t.Fatalf("self-approved: %+v", o)
	}
	createQueuedTask(t, cs.st, "t-self", fleetapi.WorkerSelector{}, false)
	cs.h.SchedulePending(ctx)
	expectTaskStarts(t, fw, "t-self")
	evs, _ := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Kind: EventKindOverride, Limit: 10})
	found := false
	for _, e := range evs {
		found = found || strings.Contains(e.Summary, "self-approval is on")
	}
	if !found {
		t.Fatal("no fleet event says the orchestrator approved it")
	}
}

func TestPolicyOverrideRulesValidated(t *testing.T) {
	t.Parallel()
	cs, _ := breakGlassSetup(t)
	for _, rules := range [][]string{nil, {"bedtime"}} {
		if _, err := cs.h.createOverride(orchestratorCtx("c"), "c", fleetapi.RequestOverrideInput{
			Scope: store.OverrideScopePolicy, Target: "box", Rules: rules, DurationMinutes: 5, Reason: "x",
		}); err == nil {
			t.Fatalf("rules %v accepted", rules)
		}
	}
}

// A session override's target is a task or a chat, by id or sid.
func TestSessionOverrideTargetIsTaskOrChat(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.connectWorker(t, testWorkerInfo("w1", "box"), nil, "w1")
	ctx := context.Background()
	if err := cs.st.CreateTask(ctx, store.Task{ID: "t-held", WorkerID: "w1", Agent: "claude", Workdir: "/work", Prompt: "go", Status: protocol.TaskStatusRunning}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.CreateChatSession(ctx, store.ChatSession{ID: "c-held", WorkerID: "w1", Backend: store.ChatBackendAgent, Status: protocol.ChatStatusIdle}); err != nil {
		t.Fatal(err)
	}
	task, _ := cs.st.GetTask(ctx, "t-held")
	chat, _ := cs.st.GetChatSession(ctx, "c-held")
	request := func(target string) (store.Override, error) {
		return cs.h.createOverride(orchestratorCtx("c-orch"), "c-orch", fleetapi.RequestOverrideInput{
			Scope: store.OverrideScopeSession, Target: target, DurationMinutes: 10, Reason: "the fix must land tonight",
		})
	}
	for _, ref := range []string{task.SID, task.ID} {
		if o, err := request(ref); err != nil || o.TaskID != task.ID || o.TargetChatID != "" || o.WorkerID != "w1" {
			t.Fatalf("task %s: %+v %v", ref, o, err)
		}
	}
	for _, ref := range []string{chat.SID, chat.ID} {
		if o, err := request(ref); err != nil || o.TargetChatID != chat.ID || o.TaskID != "" || o.WorkerID != "w1" {
			t.Fatalf("chat %s: %+v %v", ref, o, err)
		}
	}
	if _, err := request("nope"); err == nil || !strings.Contains(err.Error(), `no task or chat "nope"`) {
		t.Fatalf("unknown target: %v", err)
	}
	if _, err := request(" "); err == nil || !strings.Contains(err.Error(), "target is required for scope session") {
		t.Fatalf("no target: %v", err)
	}
}

// A client that disconnects right after approving does not lose the decision's
// effects (or crash the hub reading the expiry of a stale row).
func TestOverrideApprovalSurvivesCancelledRequest(t *testing.T) {
	t.Parallel()
	cs, fw := breakGlassSetup(t)
	o := requestPolicyOverride(t, cs, 30)
	ctx, cancel := context.WithCancel(userCtx())
	cancel()
	got, err := cs.h.applyOverrideDecision(ctx, o, true, "", cause.From(userCtx()))
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.OverrideApproved || got.ExpiresAt == nil {
		t.Fatalf("decided override = %+v", got)
	}
	payload, err := protocol.DecodePayload[protocol.WorkerDirectivesPayload](fw.expect(protocol.MsgWorkerDirectives, 3*time.Second))
	if err != nil || len(payload.PolicyLifts) != 1 {
		t.Fatalf("lift pushed: %+v %v", payload, err)
	}
}
