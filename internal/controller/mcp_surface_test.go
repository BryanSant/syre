package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/tokenbudget"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	orchestratorSchemaMaxTokens  = tokenbudget.ToolSchemas
	fleetStatus20MachineMaxToken = tokenbudget.FleetStatus20
)

func connectInMemoryMCP(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	cTrans, sTrans := mcp.NewInMemoryTransports()
	srvSess, err := srv.Connect(ctx, sTrans, nil)
	if err != nil {
		t.Fatalf("mcp server connect: %v", err)
	}
	t.Cleanup(func() { _ = srvSess.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "surface-test", Version: "1.0"}, nil)
	sess, err := client.Connect(ctx, cTrans, nil)
	if err != nil {
		t.Fatalf("mcp client connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func TestOrchestratorToolListAndSchemaTokenBudget(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	_, open, _ := openChat(t, cs, w, b, map[string]any{"fleet_tools": true})
	tok := strings.TrimPrefix(open.MCPServers[0].Headers["Authorization"], "Bearer ")
	sess, err := connectChatMCP(t, w.mcpURL(open.MCPServers[0]), tok)
	if err != nil {
		t.Fatalf("connect orchestrator MCP: %v", err)
	}
	defer sess.Close()

	listed, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	gotNames := make([]string, 0, len(listed.Tools))
	for _, tl := range listed.Tools {
		gotNames = append(gotNames, tl.Name)
	}
	slices.Sort(gotNames)

	wantOrchestrator := []string{
		"answer_question",
		"ask_user",
		"backlog",
		"control",
		"escalate_to_human",
		"fleet_status",
		"inspect",
		"manage_work",
		"memory",
		"reply",
		"request_override",
		"set_policy",
	}
	if !slices.Equal(gotNames, wantOrchestrator) {
		t.Fatalf("orchestrator tool list = %v, want %v", gotNames, wantOrchestrator)
	}

	raw, err := json.Marshal(listed.Tools, protocol.JSONOptions)
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}
	tokens := protocol.EstimateTokens(string(raw))
	t.Logf("Orchestrator serialized tool schemas: %d chars, %d tokens (budget <= %d)", len(raw), tokens, orchestratorSchemaMaxTokens)
	if tokens > orchestratorSchemaMaxTokens {
		t.Fatalf("orchestrator tool schemas = %d tokens (%d chars), exceeds budget %d", tokens, len(raw), orchestratorSchemaMaxTokens)
	}

	// External /mcp surface (with orchestrator service attached) has the 8 core tools + ask_orchestrator.
	extSrv := NewMCPServer(cs.svc, "test", cs.srv.Orchestrator())
	extSess := connectInMemoryMCP(t, extSrv)
	extListed, err := extSess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ext ListTools: %v", err)
	}
	extNames := make([]string, 0, len(extListed.Tools))
	for _, tl := range extListed.Tools {
		extNames = append(extNames, tl.Name)
	}
	slices.Sort(extNames)
	wantExt := []string{
		"ask_orchestrator",
		"backlog",
		"control",
		"fleet_status",
		"inspect",
		"manage_work",
		"memory",
		"reply",
		"request_override",
		"set_policy",
	}
	if !slices.Equal(extNames, wantExt) {
		t.Fatalf("external /mcp tool list = %v, want %v", extNames, wantExt)
	}

	// API-key orchestrator backend ToolDefinitions matches the exact 8 core fleet tools.
	defs := cs.svc.ToolDefinitions()
	apiNames := make([]string, 0, len(defs))
	for _, d := range defs {
		apiNames = append(apiNames, d.Name)
	}
	slices.Sort(apiNames)
	wantAPI := []string{
		"backlog",
		"control",
		"fleet_status",
		"inspect",
		"manage_work",
		"memory",
		"reply",
		"set_policy",
	}
	if !slices.Equal(apiNames, wantAPI) {
		t.Fatalf("API-key orchestrator tool list = %v, want %v", apiNames, wantAPI)
	}
}

func TestFleetStatusSummary20MachineTokenBudgetAndDetail(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()

	// Seed 20 machines across several capability groups (with RAM, GPU, online/offline/drained).
	now := time.Now().UTC()
	for i := 1; i <= 20; i++ {
		osName, arch, ramMB := "linux", "amd64", uint64(64*1024)
		tags := map[string]string{}
		if i <= 6 {
			tags["gpu"] = "true"
		} else if i <= 14 {
			osName, arch, ramMB = "darwin", "arm64", uint64(32*1024)
		} else {
			osName, arch, ramMB = "windows", "amd64", uint64(16*1024)
		}
		factsRaw, _ := json.Marshal(protocol.MachineFacts{
			CPUCores:   16,
			RAMTotalMB: ramMB,
			DiskFreeGB: 200,
		}, protocol.JSONOptions)
		w := store.Worker{
			ID:         fmt.Sprintf("w-%02d", i),
			SID:        fmt.Sprintf("m%02d", i),
			Name:       fmt.Sprintf("node-%02d", i),
			OS:         osName,
			Arch:       arch,
			Agents:     []string{"claude", "codex"},
			Tags:       tags,
			Status:     "offline",
			Drained:    i == 20,
			FactsJSON:  string(factsRaw),
			LastSeenAt: now,
		}
		if err := th.st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	// Add a directive to verify it appears in summary.
	until := now.Add(2 * time.Hour)
	if _, err := th.h.CreateDirective(ctx, DirectiveInput{
		Kind:   store.DirectiveProviderDisable,
		Target: "codex",
		Until:  &until,
		Reason: "quota",
	}); err != nil {
		t.Fatal(err)
	}

	res, err := th.svc.FleetStatusView(ctx, FleetStatusInput{})
	if err != nil {
		t.Fatalf("FleetStatusView summary: %v", err)
	}
	raw, err := json.Marshal(res, protocol.JSONOptions)
	if err != nil {
		t.Fatal(err)
	}
	tokens := protocol.EstimateTokens(string(raw))
	t.Logf("20-machine fleet_status summary: %d chars, %d tokens (budget <= %d): %s", len(raw), tokens, fleetStatus20MachineMaxToken, raw)
	if tokens > fleetStatus20MachineMaxToken {
		t.Fatalf("20-machine fleet_status summary = %d tokens, exceeds budget %d", tokens, fleetStatus20MachineMaxToken)
	}
	sum := res.(FleetSummaryResult)
	if sum.Total != 20 || len(sum.Groups) == 0 || len(sum.Directives) != 1 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	// detail=machines with machine filter returns per-machine facts.
	mRes, err := th.svc.FleetStatusView(ctx, FleetStatusInput{Machine: "node-01"})
	if err != nil {
		t.Fatalf("FleetStatusView machine: %v", err)
	}
	mMap := mRes.(map[string]any)
	rows := mMap["machines"].([]MachineDetailRow)
	if len(rows) != 1 || rows[0].WorkerName != "node-01" || rows[0].Facts == nil || rows[0].Facts.RAMTotalMB != 64*1024 {
		t.Fatalf("unexpected machine detail: %+v", rows)
	}
}

func TestSurfaceBacklogManageWorkControlMemoryInspect(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()

	// 1. manage_work: create_project + add_repo + batch create issues with blocked_by, repos, hints
	projRes, err := th.svc.ManageWork(ctx, ManageWorkInput{
		Action: "create_project",
		Items:  []WorkItemInput{{Title: "Billing"}},
	})
	if err != nil || len(projRes.Results) != 1 {
		t.Fatalf("create_project: %v %+v", err, projRes)
	}
	repoRes, err := th.svc.ManageWork(ctx, ManageWorkInput{
		Action: "add_repo",
		Items:  []WorkItemInput{{Project: "Billing", Title: "api", RemoteURL: "https://example.com/billing-api.git"}},
	})
	if err != nil || len(repoRes.Results) != 1 {
		t.Fatalf("add_repo: %v %+v", err, repoRes)
	}

	createRes, err := th.svc.ManageWork(ctx, ManageWorkInput{
		Action: "create",
		Items: []WorkItemInput{
			{
				Project:    "Billing",
				Title:      "Add refresh endpoint",
				Status:     store.IssueStatusReady,
				Acceptance: []string{"Rotates tokens"},
				Repos:      []string{"api"},
				Hints:      &store.IssueHints{Agent: "claude"},
			},
			{
				Project:   "Billing",
				Title:     "Retry on 401 in client",
				Status:    store.IssueStatusReady,
				BlockedBy: []string{"Add refresh endpoint"},
				Repos:     []string{"api"},
			},
		},
	})
	if err != nil || len(createRes.Results) != 2 {
		t.Fatalf("batch create: %v %+v", err, createRes)
	}
	t1ID := createRes.Results[0].(map[string]any)["id"].(string)
	t1SID := createRes.Results[0].(map[string]any)["sid"].(string)
	t2SID := createRes.Results[1].(map[string]any)["sid"].(string)

	// 2. backlog shows projects/repos and issues with blockers.
	bl, err := th.svc.Backlog(ctx, BacklogInput{Project: "Billing"})
	if err != nil {
		t.Fatalf("backlog: %v", err)
	}
	if len(bl.Projects) != 1 || len(bl.Projects[0].Repos) != 1 {
		t.Fatalf("backlog projects: %+v", bl.Projects)
	}
	if len(bl.Issues) != 2 {
		t.Fatalf("backlog issues: %+v", bl.Issues)
	}
	foundBlocker := false
	for _, tk := range bl.Issues {
		if tk.SID == t2SID && slices.Contains(tk.Blockers, t1SID) {
			foundBlocker = true
		}
	}
	if !foundBlocker {
		t.Fatalf("expected %s to be blocked by %s; got %+v", t2SID, t1SID, bl.Issues)
	}

	// 3. manage_work update + requeue + cancel
	if _, err := th.svc.ManageWork(ctx, ManageWorkInput{
		Action: "update",
		Items:  []WorkItemInput{{ID: t1SID, Priority: "P1", Agent: "claude", Model: "sonnet", Machine: "box1"}},
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if tk, err := th.st.GetIssue(ctx, t1ID); err != nil || tk.Hints.Agent != "claude" || tk.Hints.Model != "sonnet" || tk.Hints.Machine != "box1" {
		t.Fatalf("update top-level hints: %+v err=%v", tk.Hints, err)
	}
	// Switching agent without a new model clears the previous agent's model hint.
	if _, err := th.svc.ManageWork(ctx, ManageWorkInput{
		Action: "update",
		Items:  []WorkItemInput{{ID: t1SID, Agent: "agy"}},
	}); err != nil {
		t.Fatalf("update agent switch: %v", err)
	}
	if tk, err := th.st.GetIssue(ctx, t1ID); err != nil || tk.Hints.Agent != "agy" || tk.Hints.Model != "" {
		t.Fatalf("update agent switch hints: %+v err=%v", tk.Hints, err)
	}
	if _, err := th.svc.ManageWork(ctx, ManageWorkInput{
		Action: "requeue",
		Items:  []WorkItemInput{{ID: t1SID, Note: "retry"}},
	}); err != nil {
		t.Fatalf("requeue: %v", err)
	}
	if _, err := th.svc.ManageWork(ctx, ManageWorkInput{
		Action: "cancel",
		Items:  []WorkItemInput{{ID: t2SID, Note: "superseded"}},
	}); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	// 4. control: autopilot play/pause and refuse-on-/mcp for resume/undrain
	if _, err := th.svc.Control(ctx, ControlInput{Scope: "project", Target: "Billing", Action: "autopilot_play"}, nil); err != nil {
		t.Fatalf("control autopilot_play: %v", err)
	}
	if _, err := th.svc.Control(ctx, ControlInput{Scope: "project", Target: "Billing", Action: "autopilot_pause"}, nil); err != nil {
		t.Fatalf("control autopilot_pause: %v", err)
	}
	if _, err := th.svc.Control(ctx, ControlInput{Scope: "fleet", Action: "pause"}, nil); err != nil {
		t.Fatalf("control fleet pause: %v", err)
	}
	if _, err := th.svc.Control(ctx, ControlInput{Scope: "fleet", Action: "resume"}, nil); err == nil {
		t.Fatal("expected control fleet resume without confirm to refuse")
	}
	if _, err := th.svc.Control(ctx, ControlInput{Scope: "machine", Target: "box", Action: "undrain"}, nil); err == nil {
		t.Fatal("expected control machine undrain without confirm to refuse")
	}

	// 5. memory save & recall
	if _, err := th.svc.Memory(ctx, MemoryInput{Action: "save", Scope: "fleet", Key: "k1", Summary: "remember this"}); err != nil {
		t.Fatalf("memory save: %v", err)
	}
	rec, err := th.svc.Memory(ctx, MemoryInput{Action: "recall", Scope: "fleet"})
	if err != nil {
		t.Fatalf("memory recall: %v", err)
	}
	if entries := rec.(map[string]any)["entries"].([]store.MemoryEntry); len(entries) != 1 || entries[0].Key != "k1" {
		t.Fatalf("unexpected memory entries: %+v", entries)
	}

	// 6. inspect kind=events and kind=audit
	evRes, err := th.svc.Inspect(ctx, InspectRequest{Kind: protocol.InspectKindEvents})
	if err != nil || !strings.Contains(evRes.Text, "events") {
		t.Fatalf("inspect events: %v %+v", err, evRes)
	}
	auRes, err := th.svc.Inspect(ctx, InspectRequest{Kind: protocol.InspectKindAudit})
	if err != nil || !strings.Contains(auRes.Text, "events") {
		t.Fatalf("inspect audit: %v %+v", err, auRes)
	}
}

func TestReplyEnforcesAnswerQuestionRules(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.AskUserTimeout = 10 * time.Second
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	_, openWorker, _ := openChat(t, cs, w, b, nil)
	_, openCmdr, _ := openChat(t, cs, w, b, map[string]any{"fleet_tools": true})

	workerSess, err := connectChatMCP(t, w.mcpURL(openWorker.MCPServers[0]), strings.TrimPrefix(openWorker.MCPServers[0].Headers["Authorization"], "Bearer "))
	if err != nil {
		t.Fatal(err)
	}
	defer workerSess.Close()
	cmdrSess, err := connectChatMCP(t, w.mcpURL(openCmdr.MCPServers[0]), strings.TrimPrefix(openCmdr.MCPServers[0].Headers["Authorization"], "Bearer "))
	if err != nil {
		t.Fatal(err)
	}
	defer cmdrSess.Close()

	// Worker asks an open question (NOT delegated).
	go func() {
		_, _ = workerSess.CallTool(context.Background(), &mcp.CallToolParams{
			Name: "ask_user",
			Arguments: map[string]any{
				"question": "Deploy now?",
				"context":  "Testing reply rules",
				"why_now":  "Need go/no-go",
				"options": []map[string]any{
					{"label": "Yes", "consequence": "Deploys"},
					{"label": "No", "consequence": "Waits"},
				},
			},
		})
	}()
	var q store.Question
	waitFor(t, 5*time.Second, "open question", func() bool {
		qs, _ := cs.st.ListQuestions(context.Background(), store.QuestionFilter{Statuses: []string{store.QuestionOpen}})
		if len(qs) == 1 {
			q = qs[0]
			return true
		}
		return false
	})

	// Orchestrator calling reply on a non-delegated question MUST be refused.
	res, err := cmdrSess.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "reply",
		Arguments: map[string]any{"target": q.SID, "message": "Yes"},
	})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatalf("expected reply on non-delegated question to be refused, got %+v", res)
	}

	// Clean up open question so the worker goroutine exits cleanly.
	_, _ = cs.api(t, http.MethodPost, "/api/questions/"+q.SID+"/answer", map[string]any{"option_id": q.Options[0].ID})
}

func TestSurfaceProfileFiltering(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)

	toolNames := func(profile SurfaceProfile) []string {
		srv := NewMCPServerWithProfile(cs.svc, "test", profile, cs.srv.Orchestrator())
		sess := connectInMemoryMCP(t, srv)
		listed, err := sess.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		out := make([]string, 0, len(listed.Tools))
		for _, tl := range listed.Tools {
			out = append(out, tl.Name)
		}
		slices.Sort(out)
		return out
	}

	ro := toolNames(SurfaceProfile{ReadOnly: true})
	wantRO := []string{"ask_orchestrator", "backlog", "fleet_status", "inspect"}
	if !slices.Equal(ro, wantRO) {
		t.Fatalf("ReadOnly tools = %v, want %v", ro, wantRO)
	}

	allow := toolNames(SurfaceProfile{AllowTools: []string{"fleet_status", "inspect"}})
	wantAllow := []string{"fleet_status", "inspect"}
	if !slices.Equal(allow, wantAllow) {
		t.Fatalf("AllowTools = %v, want %v", allow, wantAllow)
	}

	deny := toolNames(SurfaceProfile{DenyTools: []string{"set_policy", "request_override", "ask_orchestrator"}})
	for _, forbidden := range []string{"set_policy", "request_override", "ask_orchestrator"} {
		if slices.Contains(deny, forbidden) {
			t.Fatalf("DenyTools still exposed %q: %v", forbidden, deny)
		}
	}

	if (SurfaceProfile{AllowTools: []string{"b", "a"}}).Key() != (SurfaceProfile{AllowTools: []string{"a", "b"}}).Key() {
		t.Fatal("SurfaceProfile.Key() must be order-independent for AllowTools")
	}
}

func TestExecutorMCPOmitsSetPolicyWhenPolicyWritesNoneAndRebuilds(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	w := cs.connectAgentWorker(t, "w1", "box", claudeAccount("claude", true))
	b := cs.dialBrowser(t)
	_, open, _ := openChat(t, cs, w, b, map[string]any{"fleet_tools": true})
	tok := strings.TrimPrefix(open.MCPServers[0].Headers["Authorization"], "Bearer ")
	mcpURL := w.mcpURL(open.MCPServers[0])

	listTools := func() []string {
		sess, err := connectChatMCP(t, mcpURL, tok)
		if err != nil {
			t.Fatalf("connectChatMCP: %v", err)
		}
		defer sess.Close()
		listed, err := sess.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		names := make([]string, 0, len(listed.Tools))
		for _, tl := range listed.Tools {
			names = append(names, tl.Name)
		}
		slices.Sort(names)
		return names
	}

	// Default (tighten): set_policy is present.
	if got := listTools(); !slices.Contains(got, "set_policy") {
		t.Fatalf("expected set_policy by default, got %v", got)
	}

	// Flip orchestrator_policy_writes to none mid-chat: cache key changes, handler rebuilds without set_policy.
	if err := cs.st.SetSettings(context.Background(), map[string]string{orchestratorPolicyWritesSetting: policyWritesNone}); err != nil {
		t.Fatal(err)
	}
	gotNone := listTools()
	if slices.Contains(gotNone, "set_policy") {
		t.Fatalf("expected set_policy omitted when policy_writes=none, got %v", gotNone)
	}
	for _, mustKeep := range []string{"ask_user", "answer_question", "escalate_to_human", "fleet_status", "backlog", "inspect", "request_override"} {
		if !slices.Contains(gotNone, mustKeep) {
			t.Fatalf("expected %q to remain when policy_writes=none, got %v", mustKeep, gotNone)
		}
	}

	// Flip back to tighten: set_policy returns.
	if err := cs.st.SetSettings(context.Background(), map[string]string{orchestratorPolicyWritesSetting: policyWritesTighten}); err != nil {
		t.Fatal(err)
	}
	if got := listTools(); !slices.Contains(got, "set_policy") {
		t.Fatalf("expected set_policy restored when policy_writes=tighten, got %v", got)
	}
}

// Only an issue has a verify_cmd: a project's or repo's gate is the repo's pipeline, so
// manage_work refuses one on create_project and add_repo rather than drop it.
func TestManageWorkRefusesProjectAndRepoVerifyCmd(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()
	for _, in := range []ManageWorkInput{
		{Action: "create_project", Items: []WorkItemInput{{Title: "Billing", VerifyCmd: "go test ./..."}}},
		{Action: "add_repo", Items: []WorkItemInput{{Title: "api", RemoteURL: "https://example.com/api.git", VerifyCmd: "go test ./..."}}},
	} {
		_, err := th.svc.ManageWork(ctx, in)
		if err == nil || !strings.Contains(err.Error(), "verify_cmd belongs to an issue") {
			t.Fatalf("%s with verify_cmd: err = %v", in.Action, err)
		}
	}
}
