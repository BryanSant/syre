package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAutopilotAutoOffOnIdleWithFinalPulseAndAudit(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	// Connect external MCP orchestrator subscribed to syre://pulse.
	mcpSrv := fleetapi.NewMCPServer(cs.svc, "test")
	cTrans, sTrans := mcp.NewInMemoryTransports()
	srvSess, err := mcpSrv.Connect(ctx, sTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srvSess.Close()
	var mu sync.Mutex
	var pulses []string
	var sess *mcp.ClientSession
	client := mcp.NewClient(&mcp.Implementation{Name: "autopilot-orchestrator", Version: "1.0"}, &mcp.ClientOptions{
		ResourceUpdatedHandler: func(hctx context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
			if req.Params.URI != fleetapi.PulseResourceURI {
				return
			}
			if res, err := sess.ReadResource(hctx, &mcp.ReadResourceParams{URI: fleetapi.PulseResourceURI}); err == nil && len(res.Contents) > 0 {
				mu.Lock()
				pulses = append(pulses, res.Contents[0].Text)
				mu.Unlock()
			}
		},
	})
	sess, err = client.Connect(ctx, cTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.Subscribe(ctx, &mcp.SubscribeParams{URI: fleetapi.PulseResourceURI}); err != nil {
		t.Fatal(err)
	}

	proj, repo := createProjectAndRepo(t, cs.st, "AutoFinish", true, false)
	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Single autopilot issue",
		Status:    store.IssueStatusReady,
		Hints:     store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	fw := cs.connectAgentWorker(t, "w-auto", "box-auto", mockAccount("mock", true))
	cs.h.SchedulePending(ctx)

	openEnv := fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	open, _ := protocol.DecodePayload[protocol.AgentChatOpen](openEnv)
	_ = fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)

	// While running: project is playing, counts show 1 running.
	stRunning, err := cs.h.ProjectAutopilotState(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stRunning.Play || stRunning.State != fleetapi.AutopilotStatePlaying || stRunning.Counts.Running != 1 || stRunning.Counts.Dispatchable != 0 {
		t.Fatalf("unexpected running state: %+v", stRunning)
	}

	// Elicitation -> awaiting_decision keeps autopilot ON (awaiting_decision counts as work left).
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID:      open.ChatID,
		Seq:         1,
		Kind:        protocol.EventElicitation,
		Elicitation: &protocol.AgentElicitation{ID: "e-1", Kind: protocol.ElicitQuestion, Title: "Confirm?"},
	})
	waitFor(t, 3*time.Second, "issue awaiting_decision", func() bool {
		cur, err := cs.st.GetIssue(ctx, tk.ID)
		return err == nil && cur.Status == store.IssueStatusAwaitingDecision
	})
	if pNow, _ := cs.st.GetProject(ctx, proj.ID); !pNow.Autopilot {
		t.Fatalf("autopilot must stay on while an issue is in awaiting_decision")
	}

	// Elicitation resolved, then turn ends -> issue moves to review (review does NOT count as work left for autopilot).
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID:      open.ChatID,
		Seq:         2,
		Kind:        protocol.EventElicitationOK,
		Elicitation: &protocol.AgentElicitation{ID: "e-1"},
	})
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID:     open.ChatID,
		Seq:        3,
		Kind:       protocol.EventTurnEnd,
		StopReason: "end_turn",
		Digest:     &protocol.RunDigest{IssueSID: tk.SID, Status: protocol.DigestStatusReview, Summary: "Done"},
	})
	waitFor(t, 3*time.Second, "issue reaches review and autopilot turns off", func() bool {
		pNow, err := cs.st.GetProject(ctx, proj.ID)
		return err == nil && !pNow.Autopilot
	})

	stDone, err := cs.h.ProjectAutopilotState(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stDone.Play || stDone.State != fleetapi.AutopilotStateFinished || stDone.Counts.Dispatchable != 0 || stDone.Counts.Running != 0 || stDone.Counts.AwaitingDecision != 0 || stDone.Counts.Review != 1 {
		t.Fatalf("unexpected finished state: %+v", stDone)
	}

	// Final pulse fires once with board_idle and final autopilot off state.
	waitFor(t, 3*time.Second, "final board_idle pulse", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range pulses {
			if strings.Contains(p, "idle") {
				return true
			}
		}
		return false
	})
	// Play went off before the final pulse was recorded, and idle checks run one at a time
	// reading Play, so no later check records another board_idle. Once every recorded
	// pulse has been delivered, the pulses received so far are all there are.
	waitPulsesDelivered(t, cs.h)
	if n := countPulseEvents(t, cs.st, protocol.PulseTriggerBoardIdle); n != 1 {
		t.Fatalf("expected exactly 1 board_idle pulse trigger recorded, got %d", n)
	}

	mu.Lock()
	idlePulses := 0
	var lastIdle string
	for _, p := range pulses {
		if strings.Contains(p, "idle") {
			idlePulses++
			lastIdle = p
		}
	}
	mu.Unlock()
	if idlePulses != 1 {
		t.Fatalf("expected exactly 1 board_idle pulse, got %d (%v)", idlePulses, pulses)
	}
	if !strings.HasPrefix(lastIdle, "[SYRE PULSE | autopilot off |") {
		t.Fatalf("expected final pulse to report autopilot off, got:\n%s", lastIdle)
	}

	// Audit log and fleet events both record "autopilot finished".
	audits, err := cs.st.ListAudit(ctx, store.AuditFilter{Action: audit.AutopilotFinish, Limit: 10})
	if err != nil || len(audits) == 0 {
		t.Fatalf("expected %s audit event, got %+v (err=%v)", audit.AutopilotFinish, audits, err)
	}
	if !strings.Contains(strings.ToLower(audits[0].Message), "autopilot finished") {
		t.Fatalf("unexpected audit message: %q", audits[0].Message)
	}
	events, err := cs.st.ListFleetEvents(ctx, store.FleetEventFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	sawFinishedEvent := false
	for _, ev := range events {
		if ev.Action == "autopilot_finished" && strings.Contains(strings.ToLower(ev.Summary), "autopilot finished") {
			sawFinishedEvent = true
			break
		}
	}
	if !sawFinishedEvent {
		t.Fatalf("expected autopilot_finished fleet event, got %+v", events)
	}
}

func TestAutopilotPrecedenceFleetPauseAndProjectPause(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := audit.WithActor(context.Background(), "tester", audit.SourceREST)

	// Two projects: A (default off) and B (default off), each with one ready repo-bound issue.
	projA, repoA := createProjectAndRepo(t, th.st, "Alpha", false, false)
	projB, repoB := createProjectAndRepo(t, th.st, "Beta", false, false)

	mkIssue := func(projID, repoID, title string) store.Issue {
		tk, err := th.st.CreateIssue(ctx, store.Issue{
			ProjectID: projID, Kind: store.IssueKindFeature, Title: title,
			Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := th.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repoID}); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	tkA := mkIssue(projA.ID, repoA.ID, "Alpha work")
	tkB := mkIssue(projB.ID, repoB.ID, "Beta work")

	fw := th.connectWorker(t, testWorkerInfo("w-1", "box-1"), nil, "w-1")
	th.markChatCapable(t)

	// 1. Pause project B, then Pause everything, then turn global autopilot ON.
	// Global play kicks the scheduler. The pause has to be stored first so that
	// kick, and any pass still running from the worker hello, observes it.
	if _, err := th.h.SetProjectAutopilot(ctx, projB.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := th.h.PauseEverything(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := th.h.SetGlobalAutopilot(ctx, true); err != nil {
		t.Fatal(err)
	}

	// Fleet pause blocks dispatch even though global autopilot is ON.
	th.h.SchedulePending(ctx)
	if got := fw.drain(protocol.MsgAgentChatOpen, 200*time.Millisecond); len(got) != 0 {
		t.Fatalf("fleet pause must block autopilot dispatch, got %d opens", len(got))
	}
	stA, _ := th.h.ProjectAutopilotState(ctx, projA.ID)
	if stA.Play || !stA.FleetPaused || stA.State != fleetapi.AutopilotStatePaused {
		t.Fatalf("expected Alpha paused while fleet paused, got %+v", stA)
	}

	// 2. Resume fleet: Alpha dispatches (global ON, not paused), Beta stays ready (explicitly paused > global).
	if _, err := th.h.ResumeEverything(ctx); err != nil {
		t.Fatal(err)
	}
	openEnv := fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	open, _ := protocol.DecodePayload[protocol.AgentChatOpen](openEnv)
	_ = fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	if open.IssueSID != tkA.SID {
		t.Fatalf("expected Alpha issue %s to dispatch, got %s", tkA.SID, open.IssueSID)
	}
	if extra := fw.drain(protocol.MsgAgentChatOpen, 200*time.Millisecond); len(extra) != 0 {
		t.Fatalf("explicitly paused project Beta must not dispatch when global is on, got %d extra opens", len(extra))
	}
	curB, _ := th.st.GetIssue(ctx, tkB.ID)
	if curB.Status != store.IssueStatusReady {
		t.Fatalf("expected Beta issue still ready, got %s", curB.Status)
	}
	stB, _ := th.h.ProjectAutopilotState(ctx, projB.ID)
	if stB.Play || !stB.AutopilotPaused || !stB.Global || stB.State != fleetapi.AutopilotStatePaused {
		t.Fatalf("expected Beta explicitly paused under global=true, got %+v", stB)
	}
}

func TestAutopilotRESTMCPAndAuditAttribution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "autopilot-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := config.DefaultControllerConfig()
	cfg.NoAuth = true
	srv := mustNewServer(t, cfg, st, nil, "test")
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer srv.Close()

	doReq := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		var r *http.Request
		if body != "" {
			r, _ = http.NewRequest(method, ts.URL+path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r, _ = http.NewRequest(method, ts.URL+path, nil)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.UnmarshalRead(resp.Body, &out)
		return resp.StatusCode, out
	}

	// Create project via REST.
	code, proj := doReq(http.MethodPost, "/api/projects", `{"name":"Billing"}`)
	if code != http.StatusCreated {
		t.Fatalf("POST /api/projects = %d %v", code, proj)
	}
	projID := proj["id"].(string)
	projSID := proj["sid"].(string)

	// GET /api/projects/{id}/autopilot (works with SID too).
	code, ap0 := doReq(http.MethodGet, "/api/projects/"+projSID+"/autopilot", "")
	if code != http.StatusOK || ap0["play"] != false || ap0["state"] != string(fleetapi.AutopilotStatePaused) {
		t.Fatalf("GET project autopilot = %d %v", code, ap0)
	}

	// POST /api/projects/{id}/autopilot {"play": true} (user via UI/REST).
	code, ap1 := doReq(http.MethodPost, "/api/projects/"+projID+"/autopilot", `{"play":true}`)
	if code != http.StatusOK || ap1["play"] != true || ap1["state"] != string(fleetapi.AutopilotStatePlaying) {
		t.Fatalf("POST project autopilot play=true = %d %v", code, ap1)
	}

	// Global via PUT /api/settings {"autopilot_global": true}.
	code, setResp := doReq(http.MethodPut, "/api/settings", `{"autopilot_global":true}`)
	if code != http.StatusOK || setResp["autopilot_global"] != true {
		t.Fatalf("PUT /api/settings autopilot_global = %d %v", code, setResp)
	}
	code, fleetAP := doReq(http.MethodGet, "/api/autopilot", "")
	if code != http.StatusOK || fleetAP["global"] != true || fleetAP["state"] != string(fleetapi.AutopilotStatePlaying) {
		t.Fatalf("GET /api/autopilot = %d %v", code, fleetAP)
	}

	// MCP tool: autopilot(project, action: pause|play|status) attributed to orchestrator.
	mcpSrv := fleetapi.NewMCPServer(serverControlPlane{FleetService: srv.Service()}, "test")
	cTrans, sTrans := mcp.NewInMemoryTransports()
	srvSess, err := mcpSrv.Connect(ctx, sTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srvSess.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "orchestrator", Version: "1.0"}, nil)
	sess, err := client.Connect(ctx, cTrans, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Call MCP control(scope="project", target="Billing", action="autopilot_pause").
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "control",
		Arguments: map[string]any{"scope": "project", "target": "Billing", "action": "autopilot_pause"},
	})
	if err != nil || res.IsError {
		t.Fatalf("MCP control autopilot_pause failed: err=%v res=%+v", err, res)
	}
	var mcpState fleetapi.AutopilotProjectState
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &mcpState); err != nil {
		t.Fatal(err)
	}
	if mcpState.Play || !mcpState.AutopilotPaused || mcpState.State != fleetapi.AutopilotStatePaused {
		t.Fatalf("unexpected MCP pause result: %+v", mcpState)
	}

	// Orchestrator-attributed call (mirrors per-chat orchestrator MCP context).
	cmdCtx := audit.WithActor(ctx, "orchestrator", audit.SourceOrchestrator)
	if _, err := srv.Hub().Autopilot(cmdCtx, fleetapi.AutopilotInput{Project: projSID, Action: "play"}); err != nil {
		t.Fatalf("orchestrator autopilot play: %v", err)
	}
	// Global autopilot state reflected in fleet_status summary via MCP.
	resStatus, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "fleet_status",
		Arguments: map[string]any{},
	})
	if err != nil || resStatus.IsError {
		t.Fatalf("MCP fleet_status failed: err=%v res=%+v", err, resStatus)
	}
	var sumOut fleetapi.FleetSummaryResult
	if err := json.Unmarshal([]byte(resStatus.Content[0].(*mcp.TextContent).Text), &sumOut); err != nil {
		t.Fatal(err)
	}
	if sumOut.Autopilot != fleetapi.AutopilotStatePlaying {
		t.Fatalf("unexpected MCP fleet_status autopilot state: %+v", sumOut)
	}

	// Verify audit attribution: REST ("rest"), MCP ("mcp"), and orchestrator ("orchestrator").
	audits, err := st.ListAudit(ctx, store.AuditFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	sources := map[audit.Source]bool{}
	for _, a := range audits {
		if a.Action == audit.AutopilotPlay || a.Action == audit.AutopilotPause {
			sources[a.Source] = true
		}
	}
	for _, want := range []audit.Source{audit.SourceREST, audit.SourceMCP, audit.SourceOrchestrator} {
		if !sources[want] {
			t.Fatalf("expected audit source %q in autopilot audits, got sources=%v audits=%+v", want, sources, audits)
		}
	}
}

// A dependent waiting on a blocker in review keeps Play on; marking the blocker done
// dispatches the dependent without anyone pressing Play again (live-run regression).
func TestAutopilotStaysOnWhileDependentWaitsOnReview(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	cs.h.PulseDebounce = 80 * time.Millisecond
	ctx := context.Background()

	proj, repo := createProjectAndRepo(t, cs.st, "Stacked", true, false)
	newIssue := func(title string) store.Issue {
		tk, err := cs.st.CreateIssue(ctx, store.Issue{
			ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: title,
			Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	a := newIssue("Blocker")
	b := newIssue("Dependent")
	if err := cs.st.AddIssueEdge(ctx, b.ID, a.ID); err != nil {
		t.Fatal(err)
	}

	fw := cs.connectAgentWorker(t, "w-stack", "box-stack", mockAccount("mock", true))
	cs.h.SchedulePending(ctx)
	open, _ := protocol.DecodePayload[protocol.AgentChatOpen](fw.expect(protocol.MsgAgentChatOpen, 3*time.Second))
	_ = fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	if open.IssueSID != a.SID {
		t.Fatalf("first dispatch = %q, want blocker %q", open.IssueSID, a.SID)
	}

	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: open.ChatID, Seq: 1, Kind: protocol.EventTurnEnd, StopReason: "end_turn",
		Digest: &protocol.RunDigest{IssueSID: a.SID, Status: protocol.DigestStatusReview, Summary: "Done"},
	})
	waitFor(t, 3*time.Second, "blocker in review", func() bool {
		cur, err := cs.st.GetIssue(ctx, a.ID)
		return err == nil && cur.Status == store.IssueStatusReview
	})
	// The idle check the review transition runs reads only the board, which stays as it
	// is until the blocker is marked done: run that check now, then Play must still be on.
	cs.h.checkProjectBoardIdle(ctx, proj.ID)
	if p, _ := cs.st.GetProject(ctx, proj.ID); !p.Autopilot {
		t.Fatal("Play turned off while a dependent was waiting on an issue in review")
	}

	if code, raw := cs.api(t, http.MethodPatch, "/api/issues/"+a.ID, map[string]any{"status": "done"}); code != http.StatusOK {
		t.Fatalf("mark blocker done: %d %s", code, raw)
	}
	env := expectWhere(t, fw, protocol.MsgAgentChatOpen, 3*time.Second, func(env protocol.Envelope) bool {
		p, _ := protocol.DecodePayload[protocol.AgentChatOpen](env)
		return p.IssueSID == b.SID
	})
	if env.Type != protocol.MsgAgentChatOpen {
		t.Fatalf("dependent was not dispatched after its blocker was done")
	}
}

// waitPulsesDelivered waits until the hub has delivered every pulse trigger recorded so
// far: no delivery is pending and the MCP cursor is at the newest pulse event. Taking
// the delivery lock then waits out a delivery still notifying its MCP servers.
func waitPulsesDelivered(t *testing.T, h *Hub) {
	t.Helper()
	ctx := context.Background()
	waitFor(t, 20*time.Second, "every recorded pulse delivered", func() bool {
		h.pulse.mu.Lock()
		pending, cursor := h.pulse.pending, h.pulse.mcpCursor
		h.pulse.mu.Unlock()
		if pending {
			return false
		}
		newest, err := h.store.ListFleetEvents(ctx, store.FleetEventFilter{Kind: store.EventKindPulse, Limit: 1})
		return err == nil && (len(newest) == 0 || newest[0].ID <= cursor)
	})
	h.pulse.deliverMu.Lock()
	//nolint:staticcheck // SA2001: the lock is taken only as a barrier: it waits for a delivery under way
	h.pulse.deliverMu.Unlock()
}

// countPulseEvents counts the recorded pulse triggers of kind.
func countPulseEvents(t *testing.T, st store.Store, kind protocol.PulseTriggerKind) int {
	t.Helper()
	evs, err := st.ListFleetEvents(context.Background(), store.FleetEventFilter{Kind: store.EventKindPulse, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range evs {
		if e.Action == string(kind) {
			n++
		}
	}
	return n
}
