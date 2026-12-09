package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/orchestrator"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/sessionmove"
	"github.com/BryanSant/syre/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Scheduling surface (SYR-QGCRG): the scheduling capabilities are actions on the lean
// tools, answer the same over the hub's own MCP and over `syre mcp` (REST), and leave
// policy and rules read-only.

// schedSessions are MCP clients of the in-process surface (FleetService) and of the
// REST-backed one `syre mcp` serves (RemoteFleetClient against the test hub).
func schedSessions(t *testing.T, cs *chatServer) (direct, remote *mcp.ClientSession) {
	t.Helper()
	direct = connectInMemoryMCP(t, fleetapi.NewMCPServer(cs.svc, "test"))
	// The remote surface is what syre mcp serves: its REST calls say they come from an
	// MCP client (an agent, as the direct surface's calls are automatic work).
	rc := fleetapi.NewRemoteFleetClient(cs.ts.URL, "")
	rc.Source = audit.SourceMCP
	remote = connectInMemoryMCP(t, fleetapi.NewMCPServer(rc, "test"))
	return direct, remote
}

// callBoth calls a tool on both surfaces and returns each result's text and whether it
// was an error.
func callBoth(t *testing.T, direct, remote *mcp.ClientSession, name string, args map[string]any) (d, r string, dErr, rErr bool) {
	t.Helper()
	call := func(s *mcp.ClientSession) (string, bool) {
		res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return err.Error(), true
		}
		return toolText(res), res.IsError
	}
	d, dErr = call(direct)
	r, rErr = call(remote)
	return d, r, dErr, rErr
}

// schedFleet is two connected machines (a small and a big one), a work profile, a
// placement rule, and an ad-hoc task that failed with oom on the small machine and was
// migrated to the big one (attempt 2 continues attempt 1 on another task).
type schedFleet struct {
	cs            *chatServer
	oldTask       store.Task
	newTask       store.Task
	first, second store.Attempt
	ruleID        string
}

func newSchedFleet(t *testing.T) *schedFleet {
	t.Helper()
	cs := newChatServer(t)
	ctx := t.Context()
	cs.connectWorker(t, testWorkerInfo("w-z-big", "big"), nil, "w-z-big")
	cs.connectWorker(t, testWorkerInfo("w-a-small", "small"), nil, "w-a-small")
	cs.h.mu.Lock()
	cs.h.workerMetrics["w-a-small"] = &protocol.WorkerMetrics{MemTotalMB: 8192, MemUsedMB: 4096}
	cs.h.workerMetrics["w-z-big"] = &protocol.WorkerMetrics{MemTotalMB: 65536, MemUsedMB: 8192}
	cs.h.mu.Unlock()
	if err := cs.st.UpsertWorkProfile(ctx, store.WorkProfile{WorkKey: "ml/train", MachineClass: "linux/amd64", Runs: 3, PeakRSSMaxMB: 6000}); err != nil {
		t.Fatal(err)
	}
	f := &schedFleet{cs: cs}
	code, raw := cs.api(t, http.MethodPost, "/api/placement/rules", map[string]any{
		"scope_kind": "work_key", "scope_value": "ml/*", "effect": "prefer", "target_kind": "machine", "target": "big",
	})
	var rule store.PlacementRule
	if code != http.StatusCreated || json.Unmarshal(raw, &rule) != nil {
		t.Fatalf("create rule: %d %s", code, raw)
	}
	f.ruleID = rule.ID

	mk := func(sid, worker string, status protocol.TaskStatus) store.Task {
		tk := store.Task{ID: ids.UUID(), SID: sid, WorkerID: worker, Agent: "mock", Status: status, Prompt: "train",
			Workdir: "/src/train", EffectiveDir: "/src/train", Mode: "oneshot", Origin: "orchestrator", WorkKey: "ml/train",
			PermissionMode: protocol.PermissionFullAccess, OrphanPolicy: "fail", CreatedAt: time.Now().UTC()}
		if err := cs.st.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	f.oldTask = mk("t00d01", "w-a-small", protocol.TaskStatusCanceled)
	f.newTask = mk("tnew01", "w-z-big", protocol.TaskStatusCompleted)
	ended := time.Now().UTC()
	var err error
	f.first, err = cs.st.UpsertAttempt(ctx, store.Attempt{TaskID: f.oldTask.ID, Attempt: 1, WorkerID: "w-a-small", Agent: "mock",
		StartedAt: &ended, EndedAt: &ended, Status: store.AttemptFailed, FailureCategory: "oom"})
	if err != nil {
		t.Fatal(err)
	}
	f.second, err = cs.st.UpsertAttempt(ctx, store.Attempt{TaskID: f.newTask.ID, Attempt: 2, WorkerID: "w-z-big", Agent: "mock",
		StartedAt: &ended, EndedAt: &ended, Status: store.AttemptCompleted, Cause: store.AttemptCauseMigration, PrevAttemptID: f.first.ID})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSchedulingSurfaceMatchesOverRESTAndMCP(t *testing.T) {
	t.Parallel()
	f := newSchedFleet(t)
	cs := f.cs
	direct, remote := schedSessions(t, cs)

	same := func(name string, args map[string]any) string {
		t.Helper()
		d, r, dErr, rErr := callBoth(t, direct, remote, name, args)
		if dErr || rErr {
			t.Fatalf("%s %v: direct err=%v %s / remote err=%v %s", name, args, dErr, d, rErr, r)
		}
		if d != r {
			t.Fatalf("%s %v differs:\n direct %s\n remote %s", name, args, d, r)
		}
		return d
	}
	inspectText := func(raw string) string {
		var res fleetapi.InspectResult
		if err := json.Unmarshal([]byte(raw), &res); err != nil {
			t.Fatalf("inspect result %s: %v", raw, err)
		}
		return res.Text
	}

	// attempts: the migrated task's lineage reaches back to the task it left.
	text := inspectText(same("inspect", map[string]any{"kind": "attempts", "target": f.newTask.SID}))
	var hist AttemptHistory
	if err := json.Unmarshal([]byte(text), &hist); err != nil {
		t.Fatalf("attempts %s: %v", text, err)
	}
	if len(hist.Attempts) != 2 || hist.Attempts[0].ID != f.first.ID || hist.Attempts[1].ID != f.second.ID ||
		hist.Attempts[0].Machine != "small" || hist.Attempts[1].Machine != "big" ||
		hist.Attempts[0].FailureCategory != "oom" || hist.Attempts[1].Cause != store.AttemptCauseMigration {
		t.Fatalf("lineage %+v", hist.Attempts)
	}
	// REST twin: GET /api/tasks/{id}/attempts gives the same lineage.
	code, raw := cs.api(t, http.MethodGet, "/api/tasks/"+f.newTask.SID+"/attempts", nil)
	var rest AttemptHistory
	if code != http.StatusOK || json.Unmarshal(raw, &rest) != nil {
		t.Fatalf("GET attempts: %d %s", code, raw)
	}
	if b, _ := json.Marshal(rest, protocol.JSONOptions); string(b) != text {
		t.Fatalf("REST attempts differ:\n%s\n%s", b, text)
	}
	if code, _ := cs.api(t, http.MethodGet, "/api/tasks/tn9pe1/attempts", nil); code != http.StatusNotFound {
		t.Fatalf("missing task: %d", code)
	}

	// rules: all, for a work key and for a task, with the machine's name.
	for _, target := range []string{"", "ml/train", f.newTask.SID} {
		text := inspectText(same("inspect", map[string]any{"kind": "rules", "target": target}))
		var rules fleetapi.PlacementRules
		if err := json.Unmarshal([]byte(text), &rules); err != nil {
			t.Fatalf("rules %s: %v", text, err)
		}
		if len(rules.Rules) != 1 || rules.Rules[0].ID != f.ruleID || rules.Rules[0].TargetName != "big" {
			t.Fatalf("rules for %q: %s", target, text)
		}
		if (target == "") != (rules.Scope == nil) || (rules.Scope != nil && rules.Scope.WorkKey != "ml/train") {
			t.Fatalf("scope for %q: %+v", target, rules.Scope)
		}
	}
	// A work key the rule doesn't cover gets none.
	text = inspectText(same("inspect", map[string]any{"kind": "rules", "target": "web/build"}))
	if !strings.Contains(text, `"rules":[]`) {
		t.Fatalf("uncovered work key: %s", text)
	}
	code, raw = cs.api(t, http.MethodGet, "/api/placement/rules?target=ml/train", nil)
	if code != http.StatusOK || !strings.Contains(string(raw), `"target_name":"big"`) {
		t.Fatalf("GET rules?target: %d %s", code, raw)
	}

	// profile.
	text = inspectText(same("inspect", map[string]any{"kind": "profile", "target": "ml/train"}))
	if !strings.Contains(text, `"peak_rss_max_mb":6000`) {
		t.Fatalf("profile: %s", text)
	}

	// explain: the dispatch dry run says where and why, and starts nothing.
	out := same("manage_work", map[string]any{"action": "explain", "items": []any{map[string]any{
		"agent": "mock", "repo": "/src/train", "prompt": "train", "work_key": "ml/train"}}})
	var mw struct {
		Results []fleetapi.PlacementExplanation `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &mw); err != nil || len(mw.Results) != 1 {
		t.Fatalf("explain: %s %v", out, err)
	}
	// The Orchestrator's work is automatic: the small machine, whose headroom cannot fit
	// the work's 6000 MB peak, is held by admission (not ranked last).
	if r := mw.Results[0]; r.WorkerID != "w-z-big" || len(r.Detail.Ranked) != 1 || len(r.Detail.Rejected) != 1 ||
		r.Detail.Rejected[0].WorkerID != "w-a-small" || !strings.Contains(r.Detail.Rejected[0].Reason, "holding: RAM headroom") {
		t.Fatalf("explain: %+v", r)
	}
	if tasks, _ := cs.st.ListTasks(t.Context(), "", "", 10); len(tasks) != 2 {
		t.Fatalf("explain created tasks: %d", len(tasks))
	}

	// Refusals read the same on both.
	for _, c := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"manage_work", map[string]any{"action": "requeue", "items": []any{map[string]any{"id": f.newTask.SID}}}, "already ended"},
		{"manage_work", map[string]any{"action": "migrate", "items": []any{map[string]any{"id": f.newTask.SID}}}, "machine (where to move it) is required"},
		{"manage_work", map[string]any{"action": "migrate", "items": []any{map[string]any{"machine": "big"}}}, "id (the task or issue) is required"},
		{"manage_work", map[string]any{"action": "migrate", "items": []any{map[string]any{"id": f.newTask.SID, "machine": "big"}}}, "already on that machine"},
		{"inspect", map[string]any{"kind": "attempts"}, "target is required"},
		{"request_override", map[string]any{"scope": "policy", "target": "big", "rules": []any{"quiet_hours"}, "duration_minutes": 30, "reason": " "}, "reason is required"},
		{"request_override", map[string]any{"scope": "policy", "rules": []any{"quiet_hours"}, "duration_minutes": 30, "reason": "x"}, "target"},
		{"request_override", map[string]any{"scope": "policy", "target": "big", "rules": []string{"max_sessions"}, "duration_minutes": 5000, "reason": "x"}, "duration_minutes must be between"},
	} {
		d, r, dErr, rErr := callBoth(t, direct, remote, c.name, c.args)
		if !dErr || !rErr || !strings.Contains(d, c.want) || !strings.Contains(r, c.want) {
			t.Fatalf("%s %v: want %q from both:\n direct %v %s\n remote %v %s", c.name, c.args, c.want, dErr, d, rErr, r)
		}
	}
}

// Requeue of an ad-hoc task: work stranded on a machine that went away goes back to the
// queue; a task that ended, or that its connected machine still runs, is refused; a
// hold on the session refuses the Orchestrator but not the user.
func TestManageWorkRequeueTask(t *testing.T) {
	t.Parallel()
	f := newSchedFleet(t)
	cs := f.cs
	ctx := t.Context()
	orchestratorCtx := audit.WithActor(ctx, "orchestrator", audit.SourceOrchestrator)
	upsertBox(t, cs.st, "w-gone", "gone")
	mk := func(sid, worker string) store.Task {
		tk := store.Task{ID: ids.UUID(), SID: sid, WorkerID: worker, Agent: "mock", Status: protocol.TaskStatusRunning, Prompt: "x",
			Workdir: "/x", EffectiveDir: "/x", Mode: "oneshot", Origin: "orchestrator", PermissionMode: protocol.PermissionFullAccess,
			OrphanPolicy: "fail", CreatedAt: time.Now().UTC()}
		if err := cs.st.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}
		return tk
	}

	stranded := mk("tstrnd", "w-gone")
	res, err := cs.svc.ManageWork(orchestratorCtx, fleetapi.ManageWorkInput{Action: "requeue", Items: []fleetapi.WorkItemInput{{ID: stranded.SID}}})
	if err != nil || len(res.Results) != 1 {
		t.Fatalf("requeue stranded: %v %+v", err, res)
	}
	if ar, ok := res.Results[0].(fleetapi.ActionResult); !ok || !ar.OK || ar.Status != protocol.TaskStatusQueued || ar.TaskID != stranded.ID {
		t.Fatalf("requeue result %+v", res.Results[0])
	}
	if rows := transferAudits(t, cs.st, AuditTaskRequeue); len(rows) != 1 || rows[0].TaskID != stranded.ID {
		t.Fatalf("requeue audit %+v", rows)
	}

	running := mk("trnng1", "w-a-small")
	if _, err := cs.svc.ManageWork(orchestratorCtx, fleetapi.ManageWorkInput{Action: "requeue", Items: []fleetapi.WorkItemInput{{ID: running.SID}}}); err == nil ||
		!errors.Is(err, errRequeueRefused) || !strings.Contains(err.Error(), "stop it (control) or migrate it") {
		t.Fatalf("requeue of a running task: %v", err)
	}
	if code, raw := cs.api(t, http.MethodPost, "/api/tasks/"+f.newTask.SID+"/requeue", nil); code != http.StatusConflict || !strings.Contains(string(raw), "already ended") {
		t.Fatalf("REST requeue of an ended task: %d %s", code, raw)
	}

	held := mk("thxd01", "w-gone")
	if _, err := cs.st.CreateHold(ctx, store.Hold{ScopeKind: store.HoldScopeSession, TaskID: held.ID, WorkerID: "w-gone",
		Summary: "The user stopped it", Cause: store.Cause{Actor: store.ActorUser, Confidence: store.ConfidenceCertain}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.svc.ManageWork(orchestratorCtx, fleetapi.ManageWorkInput{Action: "requeue", Items: []fleetapi.WorkItemInput{{ID: held.SID}}}); err == nil ||
		!strings.Contains(err.Error(), "hold") {
		t.Fatalf("orchestrator requeue past a hold: %v", err)
	}
	// The user's own requeue (REST) is not refused by their hold.
	if code, raw := cs.api(t, http.MethodPost, "/api/tasks/"+held.SID+"/requeue", nil); code != http.StatusOK {
		t.Fatalf("user requeue: %d %s", code, raw)
	}
}

// request_override on the external /mcp: the request waits for the user, even with
// override_self_approve on (that applies only to an Orchestrator chat's own requests), and
// no MCP tool can decide it.
func TestRequestOverrideOnExternalMCPWaitsForTheUser(t *testing.T) {
	t.Parallel()
	f := newSchedFleet(t)
	cs := f.cs
	if err := cs.st.SetSettings(t.Context(), map[string]string{overrideSelfApproveSetting: "true"}); err != nil {
		t.Fatal(err)
	}
	direct, remote := schedSessions(t, cs)
	for i, sess := range []*mcp.ClientSession{direct, remote} {
		res := callTool(t, sess, "request_override", map[string]any{
			"scope": "policy", "target": "big", "rules": []any{"quiet_hours"}, "duration_minutes": 30,
			"reason": "the nightly build needs big tonight",
		})
		var out map[string]any
		if err := json.Unmarshal([]byte(toolText(res)), &out); err != nil {
			t.Fatalf("result %s: %v", toolText(res), err)
		}
		if out["status"] != store.OverridePending || !strings.Contains(toolText(res), "Waiting for the user") {
			t.Fatalf("surface %d: %s", i, toolText(res))
		}
	}
	list, err := cs.st.ListOverrides(t.Context(), store.OverrideFilter{})
	if err != nil || len(list) != 2 {
		t.Fatalf("overrides %+v %v", list, err)
	}
	for _, o := range list {
		if o.Status != store.OverridePending || o.ScopeKind != store.OverrideScopePolicy || o.WorkerID != "w-z-big" || !slices.Equal(o.Rules, []string{"quiet_hours"}) {
			t.Fatalf("override %+v", o)
		}
	}
	// Nothing on the surface approves, writes rules or edits machine policy.
	listed, err := direct.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range listed.Tools {
		raw, _ := json.Marshal(tl.InputSchema)
		for _, bad := range []string{"approve", "placement_rule", "max_sessions\":"} {
			if strings.Contains(tl.Name, bad) || strings.Contains(string(raw), "\""+bad) {
				t.Fatalf("tool %s exposes %q: %s", tl.Name, bad, raw)
			}
		}
	}
}

// Rules and machine policy stay read-only: set_policy takes only directives, and
// manage_work has no rule action.
func TestSchedulingRulesStayReadOnly(t *testing.T) {
	t.Parallel()
	f := newSchedFleet(t)
	direct, _ := schedSessions(t, f.cs)
	for _, c := range []struct {
		name string
		args map[string]any
	}{
		{"set_policy", map[string]any{"target": "big", "directive": "placement.prefer"}},
		{"manage_work", map[string]any{"action": "rule", "items": []any{map[string]any{"machine": "big"}}}},
	} {
		res, err := direct.CallTool(t.Context(), &mcp.CallToolParams{Name: c.name, Arguments: c.args})
		if err == nil && !res.IsError {
			t.Fatalf("%s %v was accepted: %s", c.name, c.args, toolText(res))
		}
	}
	rules, err := f.cs.st.ListPlacementRules(t.Context(), time.Time{})
	if err != nil || len(rules) != 1 {
		t.Fatalf("rules changed: %+v %v", rules, err)
	}
	// With orchestrator_policy_writes=none even tightening is refused.
	if err := f.cs.st.SetSettings(t.Context(), map[string]string{directive.PolicyWritesSetting: string(directive.PolicyWritesNone)}); err != nil {
		t.Fatal(err)
	}
	res, err := direct.CallTool(t.Context(), &mcp.CallToolParams{Name: "set_policy", Arguments: map[string]any{"target": "big", "directive": "machine.drain"}})
	if err == nil && (!res.IsError || !strings.Contains(toolText(res), "read-only")) {
		t.Fatalf("set_policy with writes none: %s", toolText(res))
	}
}

// manage_work action=migrate moves a running task to the other machine and answers
// with a compact summary; a hold on the session refuses the Orchestrator first.
func TestManageWorkMigrate(t *testing.T) {
	t.Parallel()
	r := newMigrateRig(t, false)
	ctx := context.Background()
	orchestratorCtx := audit.WithActor(ctx, "orchestrator", audit.SourceOrchestrator)
	hd, err := r.st.CreateHold(ctx, store.Hold{ScopeKind: store.HoldScopeSession, TaskID: r.task.ID, WorkerID: r.a,
		Summary: "The user paused it", Cause: store.Cause{Actor: store.ActorUser, Confidence: store.ConfidenceCertain}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.svc.ManageWork(orchestratorCtx, fleetapi.ManageWorkInput{Action: "migrate", Items: []fleetapi.WorkItemInput{{ID: r.task.SID, Machine: "receiver"}}})
	if !errors.Is(err, sessionmove.ErrMigrateRefused) || !strings.Contains(err.Error(), "hold") {
		t.Fatalf("migrate past a hold: %v", err)
	}
	if cur, _ := r.st.GetTask(ctx, r.task.ID); protocol.IsTerminalTaskStatus(cur.Status) {
		t.Fatalf("a refused migration stopped the task: %s", cur.Status)
	}
	if _, err := r.h.releaseHold(audit.WithActor(ctx, "tester", audit.SourceREST), hd.ID, "go ahead"); err != nil {
		t.Fatal(err)
	}

	mctx, cancel := context.WithTimeout(orchestratorCtx, 2*time.Minute)
	defer cancel()
	res, err := r.svc.ManageWork(mctx, fleetapi.ManageWorkInput{Action: "migrate", Items: []fleetapi.WorkItemInput{{ID: r.task.SID, Machine: "receiver", Note: "the disk is full"}}})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	sum, ok := res.Results[0].(MigrateSummary)
	if !ok || sum.TaskSID != r.task.SID || sum.NewTaskSID == "" || sum.From != "sender" || sum.To != "receiver" || sum.Repos != 1 || sum.Attempt != 2 {
		t.Fatalf("summary %+v", res.Results[0])
	}
	if a := migrateAudits(t, r.st, sessionmove.AuditTaskMigrate); len(a) != 1 || a[0]["reason"] != "the disk is full" {
		t.Fatalf("audits %v", a)
	}
}

func TestOrchestratorPromptDescribesSchedulingSurface(t *testing.T) {
	t.Parallel()
	// An agent without skills gets the scheduling prompt; one with skills gets the skill
	// (and a pointer to it in the prompt). Either way the guidance covers the surface.
	for agent, guidance := range map[string]string{
		"mock":   orchestrator.AgentSystemPrompt(true, "mock"),
		"claude": orchestrator.AgentSystemPrompt(true, "claude") + "\n" + orchestrator.SchedulerSkillMD,
	} {
		for _, want := range []string{"fleet_status detail=machines", "manage_work action=explain", "kind=placement", "kind=profile",
			"kind=attempts", "kind=rules", "action=migrate", "action=requeue", "request_override", "set_policy only tightens"} {
			if !strings.Contains(guidance, want) {
				t.Errorf("%s orchestrator guidance lacks %q", agent, want)
			}
		}
	}
	if strings.Contains(orchestrator.AgentSystemPrompt(false, "claude"), "Scheduling") {
		t.Error("a non-orchestrator agent chat got the scheduling prompt")
	}
	for desc, kws := range map[string][]string{
		fleetapi.ManageWorkDesc:         {"explain", "migrate", "requeue"},
		fleetapi.InspectToolDescription: {"placement", "profile", "attempts", "rules"},
		fleetapi.RequestOverrideDesc:    {"policy", "approves"},
	} {
		for _, kw := range kws {
			if !strings.Contains(desc, kw) {
				t.Errorf("tool description lacks %q: %s", kw, desc)
			}
		}
	}
}
