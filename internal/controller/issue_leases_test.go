package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/store/sqlite/sqlitetest"
)

func createProjectAndRepo(t *testing.T, st store.Store, name string, autopilot, optimistic bool) (store.Project, store.Repo) {
	t.Helper()
	ctx := context.Background()
	opt := optimistic
	if err := st.CreateProject(ctx, store.Project{
		Name:      name,
		Autopilot: autopilot,
		Autonomy:  store.AutonomyPolicy{OptimisticChaining: &opt},
	}); err != nil {
		t.Fatal(err)
	}
	projs, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := projs[len(projs)-1]
	if err := st.CreateRepo(ctx, store.Repo{
		ProjectIDs: []string{p.ID},
		Name:       "backend",
		RemoteURL:  "https://github.com/acme/" + p.ID + ".git",
	}); err != nil {
		t.Fatal(err)
	}
	repos, err := st.ListRepos(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	return p, repos[0]
}

func TestSchedulerDispatchesReadyIssueOnlyWhenAutopilotEnabled(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	ctx := context.Background()

	// Project starts with autopilot=false (default).
	proj, repo := createProjectAndRepo(t, th.st, "Billing", false, false)
	tk, err := th.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Rotate tokens",
		Body:      "Rotate refresh tokens every 15m.",
		Acceptance: []store.AcceptanceItem{
			{Text: "Invalidate token family on reuse"},
		},
		Priority: "P1",
		Status:   store.IssueStatusReady,
		Hints: store.IssueHints{
			Agent: "mock",
			Model: "mock-fast",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := th.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{
		IssueID:      tk.ID,
		RepoID:       repo.ID,
		BaseBranch:   "main",
		TargetBranch: "feat/rotate",
	}); err != nil {
		t.Fatal(err)
	}

	fw := th.connectWorker(t, testWorkerInfo("w-1", "box-1"), nil, "w-1")
	th.markChatCapable(t)
	th.h.SchedulePending(ctx)
	if got := fw.drain(protocol.MsgAgentChatOpen, 200*time.Millisecond); len(got) != 0 {
		t.Fatalf("issue in autopilot=false project must not dispatch, got %d agent.chat.open", len(got))
	}
	if cur, _ := th.st.GetIssue(ctx, tk.ID); cur.Status != store.IssueStatusReady || cur.Lease != nil {
		t.Fatalf("expected issue still ready/unleased, got %+v", cur)
	}

	// Enable autopilot on the project -> next scheduler pass dispatches it as an agent chat.
	proj.Autopilot = true
	if err := th.st.UpdateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	th.h.SchedulePending(ctx)

	openEnv := fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	open, err := protocol.DecodePayload[protocol.AgentChatOpen](openEnv)
	if err != nil {
		t.Fatal(err)
	}
	promptEnv := fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	prompt, err := protocol.DecodePayload[protocol.AgentChatPrompt](promptEnv)
	if err != nil {
		t.Fatal(err)
	}
	if open.Agent != "mock" || open.Model != "mock-fast" || open.IssueSID != tk.SID || len(open.Bindings) != 1 || open.Bindings[0].TargetBranch != "feat/rotate" {
		t.Fatalf("unexpected AgentChatOpen: %+v", open)
	}
	if prompt.ChatID != open.ChatID || !strings.Contains(prompt.Text, "Rotate tokens") || !strings.Contains(prompt.Text, "Invalidate token family on reuse") {
		t.Fatalf("dispatch prompt missing title/acceptance: %+v", prompt)
	}

	// Verify issue is running with lease pointing to the created task and chat session bound to issue.
	leased, err := th.st.GetIssue(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if leased.Status != store.IssueStatusRunning || leased.Lease == nil || leased.Lease.WorkerID != "w-1" || leased.Lease.TaskID == "" {
		t.Fatalf("unexpected leased issue state: %+v", leased)
	}
	cs, err := th.st.GetChatSession(ctx, open.ChatID)
	if err != nil {
		t.Fatal(err)
	}
	if cs.IssueID != tk.ID || cs.TaskID != leased.Lease.TaskID || cs.FleetTools {
		t.Fatalf("unexpected chat session linkage: %+v", cs)
	}
	task, err := th.st.GetTask(ctx, leased.Lease.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.IssueID != tk.ID || task.ProjectID != proj.ID || task.RepoID != repo.ID {
		t.Fatalf("unexpected task linkage: %+v", task)
	}
}

func TestIssueHeartbeatRenewalAndStatusTransitions(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	th.h.IssueLeaseTTL = 30 * time.Second
	ctx := context.Background()

	proj, repo := createProjectAndRepo(t, th.st, "Payments", true, false)
	mkReady := func(title string) store.Issue {
		tk, err := th.st.CreateIssue(ctx, store.Issue{
			ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: title,
			Status: store.IssueStatusReady, Hints: store.IssueHints{Agent: "mock"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := th.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
		return tk
	}

	tkComplete := mkReady("Complete flow")
	fw := th.connectWorker(t, testWorkerInfo("w-1", "box-1"), nil, "w-1")
	th.markChatCapable(t)

	openEnv := fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	open1, _ := protocol.DecodePayload[protocol.AgentChatOpen](openEnv)
	_ = fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)

	before, _ := th.st.GetIssue(ctx, tkComplete.ID)
	if before.Lease == nil {
		t.Fatalf("expected active lease")
	}

	// Sleep briefly and send heartbeat with active chat -> lease must extend.
	time.Sleep(50 * time.Millisecond)
	fw.send(protocol.MsgWorkerHeartbeat, protocol.WorkerHeartbeatPayload{
		ActiveChatIDs: []string{open1.ChatID},
		At:            time.Now().UTC(),
	})
	waitFor(t, 2*time.Second, "lease heartbeat to advance", func() bool {
		cur, err := th.st.GetIssue(ctx, tkComplete.ID)
		return err == nil && cur.Lease != nil && cur.Lease.ExpiresAt.After(before.Lease.ExpiresAt)
	})

	// elicitation -> issue awaiting_decision (lease kept).
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID:      open1.ChatID,
		Seq:         1,
		Kind:        protocol.EventElicitation,
		Elicitation: &protocol.AgentElicitation{ID: "e-1", Kind: protocol.ElicitQuestion, Title: "Pick color?"},
	})
	waitFor(t, 2*time.Second, "issue awaiting_decision", func() bool {
		cur, err := th.st.GetIssue(ctx, tkComplete.ID)
		return err == nil && cur.Status == store.IssueStatusAwaitingDecision && cur.Lease != nil
	})

	// elicitation_resolved -> issue back to running (lease kept).
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID:      open1.ChatID,
		Seq:         2,
		Kind:        protocol.EventElicitationOK,
		Elicitation: &protocol.AgentElicitation{ID: "e-1"},
	})
	waitFor(t, 2*time.Second, "issue back to running", func() bool {
		cur, err := th.st.GetIssue(ctx, tkComplete.ID)
		return err == nil && cur.Status == store.IssueStatusRunning && cur.Lease != nil
	})

	// turn_end (ok) -> issue review (lease released, chat stays open).
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID:     open1.ChatID,
		Seq:        3,
		Kind:       protocol.EventTurnEnd,
		StopReason: "end_turn",
		Digest: &protocol.RunDigest{
			IssueSID: tkComplete.SID,
			Status:   protocol.DigestStatusReview,
			Summary:  "Done",
		},
	})
	waitFor(t, 2*time.Second, "issue review", func() bool {
		cur, err := th.st.GetIssue(ctx, tkComplete.ID)
		return err == nil && cur.Status == store.IssueStatusReview && cur.Lease == nil
	})

	// Engine error -> issue failed + chat closed.
	// Wait for auto-off on idle after tkComplete reached review, then re-enable Play.
	waitFor(t, 2*time.Second, "autopilot auto-off after tkComplete", func() bool {
		p, err := th.st.GetProject(ctx, proj.ID)
		return err == nil && !p.Autopilot
	})
	if _, err := th.h.SetProjectAutopilot(ctx, proj.ID, true); err != nil {
		t.Fatal(err)
	}
	// The project gives up on an agent error (the default ladder retries it first).
	p, err := th.st.GetProject(ctx, proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	p.RecoveryPolicy = &store.RecoveryPolicy{Ladders: map[protocol.ErrorKind][]store.RecoveryStep{
		protocol.ErrKindAgentError: {{Action: store.RecoveryActionGiveUp}},
	}}
	if err := th.st.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	tkFail := mkReady("Fail flow")
	th.h.SchedulePending(ctx)
	openEnv2 := fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	open2, _ := protocol.DecodePayload[protocol.AgentChatOpen](openEnv2)
	_ = fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID: open2.ChatID,
		Seq:    1,
		Kind:   protocol.EventError,
		Error:  &protocol.AgentChatError{Kind: protocol.ErrKindExit, Message: "agent exited"},
	})
	waitFor(t, 2*time.Second, "issue failed", func() bool {
		cur, err := th.st.GetIssue(ctx, tkFail.ID)
		return err == nil && cur.Status == store.IssueStatusFailed && cur.Lease == nil
	})
	_ = fw.expect(protocol.MsgAgentChatClose, 3*time.Second)

	// Cancelled turn -> issue canceled + chat closed.
	waitFor(t, 2*time.Second, "autopilot auto-off after tkFail", func() bool {
		p, err := th.st.GetProject(ctx, proj.ID)
		return err == nil && !p.Autopilot
	})
	if _, err := th.h.SetProjectAutopilot(ctx, proj.ID, true); err != nil {
		t.Fatal(err)
	}
	tkCancel := mkReady("Cancel flow")
	th.h.SchedulePending(ctx)
	openEnv3 := fw.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	open3, _ := protocol.DecodePayload[protocol.AgentChatOpen](openEnv3)
	_ = fw.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	fw.send(protocol.MsgAgentChatEvent, protocol.AgentChatEvent{
		ChatID:     open3.ChatID,
		Seq:        1,
		Kind:       protocol.EventTurnEnd,
		StopReason: "cancelled",
	})
	waitFor(t, 2*time.Second, "issue canceled", func() bool {
		cur, err := th.st.GetIssue(ctx, tkCancel.ID)
		return err == nil && cur.Status == store.IssueStatusCanceled && cur.Lease == nil
	})
	_ = fw.expect(protocol.MsgAgentChatClose, 3*time.Second)
}

func TestIssueLeaseExpiryRequeuesAndRedispaches(t *testing.T) {
	t.Parallel()
	th := newTestHub(t)
	th.h.IssueLeaseTTL = 10 * time.Second
	ctx := context.Background()

	proj, repo := createProjectAndRepo(t, th.st, "ExpiryProj", true, false)
	tk, err := th.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Recoverable",
		Status: store.IssueStatusReady, OrphanPolicy: store.IssueOrphanPolicyRequeue,
		Hints: store.IssueHints{Agent: "mock"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := th.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	th.markChatCapable(t)
	fw1 := th.connectWorker(t, testWorkerInfo("w-1", "box-1"), nil, "w-1")
	env1 := fw1.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	open1, _ := protocol.DecodePayload[protocol.AgentChatOpen](env1)
	_ = fw1.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	firstLeased, _ := th.st.GetIssue(ctx, tk.ID)

	// Connect a second worker, close w-1, then expire the lease past its TTL.
	fw2 := th.connectWorker(t, testWorkerInfo("w-2", "box-2"), nil, "w-2")
	fw1.close()
	waitFor(t, 3*time.Second, "w-1 disconnect", func() bool { return !th.h.IsWorkerConnected("w-1") })

	th.h.expireIssueLeases(ctx, time.Now().UTC().Add(20*time.Second))

	env2 := fw2.expect(protocol.MsgAgentChatOpen, 3*time.Second)
	open2, _ := protocol.DecodePayload[protocol.AgentChatOpen](env2)
	_ = fw2.expect(protocol.MsgAgentChatPrompt, 3*time.Second)
	if open2.ChatID == open1.ChatID {
		t.Fatalf("re-dispatched issue should get a new chat id, got %s", open2.ChatID)
	}
	got, _ := th.st.GetIssue(ctx, tk.ID)
	if got.Status != store.IssueStatusRunning || got.Lease == nil || got.Lease.WorkerID != "w-2" || got.Lease.TaskID == firstLeased.Lease.TaskID {
		t.Fatalf("expected issue re-leased on w-2 with new task: %+v", got)
	}
	if got.Attempt != 2 {
		t.Fatalf("issue attempt = %d, want 2 after requeue", got.Attempt)
	}
	attempts, err := th.st.ListAttempts(ctx, tk.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 {
		t.Fatalf("attempts: %+v", attempts)
	}
	if attempts[0].Attempt != 1 || attempts[0].Status != store.AttemptFailed || attempts[0].FailureCategory != protocol.ErrKindLost ||
		attempts[0].WorkerID != "w-1" || attempts[0].TaskID != firstLeased.Lease.TaskID {
		t.Fatalf("lost attempt: %+v", attempts[0])
	}
	if attempts[1].Attempt != 2 || attempts[1].Status != "" || attempts[1].WorkerID != "w-2" {
		t.Fatalf("redispatched attempt: %+v", attempts[1])
	}
}

func TestIssueLeaseBreakRESTAndAutopilotPatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := sqlitetest.Open(ctx, filepath.Join(t.TempDir(), "lease-rest.db"))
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

	req := func(method, path, body string) (int, map[string]any) {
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

	// Create project (autopilot defaults to false) and toggle via PATCH /api/projects/{id}.
	code, proj := req(http.MethodPost, "/api/projects", `{"name":"WebApp"}`)
	if code != http.StatusCreated || proj["autopilot"] != false {
		t.Fatalf("POST /api/projects = %d %v", code, proj)
	}
	projID := proj["id"].(string)

	code, patched := req(http.MethodPatch, "/api/projects/"+projID, `{"autopilot":true}`)
	if code != http.StatusOK || patched["autopilot"] != true {
		t.Fatalf("PATCH /api/projects autopilot = %d %v", code, patched)
	}

	// Settings: update issue_lease_ttl_seconds.
	code, settingsResp := req(http.MethodPut, "/api/settings", `{"issue_lease_ttl_seconds":120}`)
	if code != http.StatusOK || int(settingsResp["issue_lease_ttl_seconds"].(float64)) != 120 {
		t.Fatalf("PUT /api/settings = %d %v", code, settingsResp)
	}

	// Create repo & issue, claim it, then break lease via /requeue and /cancel.
	code, repo := req(http.MethodPost, "/api/projects/"+projID+"/repos", `{"name":"app","remote_url":"https://github.com/acme/app.git"}`)
	if code != http.StatusCreated {
		t.Fatalf("POST repo = %d %v", code, repo)
	}
	repoID := repo["id"].(string)

	code, tk := req(http.MethodPost, "/api/issues", `{"project_id":"`+projID+`","kind":"feature","title":"Break lease","status":"ready"}`)
	if code != http.StatusCreated {
		t.Fatalf("POST issue = %d %v", code, tk)
	}
	tkID := tk["id"].(string)
	code, _ = req(http.MethodPut, "/api/issues/"+tkID+"/repos/"+repoID, `{}`)
	if code != http.StatusOK {
		t.Fatalf("PUT binding = %d", code)
	}

	if _, ok, err := st.ClaimIssue(ctx, tkID, "w-offline", "task-offline", time.Now().UTC(), 5*time.Minute); err != nil || !ok {
		t.Fatalf("ClaimIssue: ok=%v err=%v", ok, err)
	}

	// POST /api/issues/{id}/requeue breaks lease and audits.
	code, reqOut := req(http.MethodPost, "/api/issues/"+tkID+"/requeue", `{"note":"worker stuck"}`)
	if code != http.StatusOK || reqOut["status"] != string(store.IssueStatusReady) || reqOut["lease"] != nil {
		t.Fatalf("POST requeue = %d %v", code, reqOut)
	}

	// Claim again and POST /api/issues/{id}/cancel.
	if _, ok, err := st.ClaimIssue(ctx, tkID, "w-offline", "task-offline", time.Now().UTC(), 5*time.Minute); err != nil || !ok {
		t.Fatalf("ClaimIssue 2: ok=%v err=%v", ok, err)
	}
	code, canOut := req(http.MethodPost, "/api/issues/"+tkID+"/cancel", `{"note":"no longer needed"}`)
	if code != http.StatusOK || canOut["status"] != string(store.IssueStatusCanceled) || canOut["lease"] != nil {
		t.Fatalf("POST cancel = %d %v", code, canOut)
	}

	// Audit log contains both issue.requeue and issue.cancel.
	audits, err := st.ListAudit(ctx, store.AuditFilter{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, a := range audits {
		seen[a.Action] = true
	}
	if !seen[audit.IssueRequeue] || !seen[audit.IssueCancel] {
		t.Fatalf("expected %s and %s in audit log, got %+v", audit.IssueRequeue, audit.IssueCancel, audits)
	}
}

// A run that changed .syre/ waits for a person's Approve whatever the autonomy policy
// says: under optimistic_chaining a review blocker normally lets its dependents start,
// but not one flagged syre_changed (docs/design/factory.md).
func TestOptimisticChainingWaitsForApproveOfASyreChange(t *testing.T) {
	t.Parallel()
	opt := true
	proj := store.Project{ID: "p1", Autonomy: store.AutonomyPolicy{OptimisticChaining: &opt}}
	projs := map[string]store.Project{proj.ID: proj}
	dep := store.Issue{ID: "dep", ProjectID: proj.ID, Status: store.IssueStatusReady}
	edges := []store.IssueEdge{{IssueID: dep.ID, BlockedByID: "blk"}}
	for _, tc := range []struct {
		status      store.IssueStatus
		syreChanged bool
		optimistic  bool
		blocked     bool
	}{
		{store.IssueStatusReview, false, true, false},
		{store.IssueStatusReview, true, true, true},
		{store.IssueStatusReview, false, false, true},
		{store.IssueStatusDone, true, true, false},
		{store.IssueStatusRunning, false, true, true},
	} {
		blk := store.Issue{ID: "blk", ProjectID: proj.ID, Status: tc.status, SyreChanged: tc.syreChanged}
		o := tc.optimistic
		projs[proj.ID] = store.Project{ID: proj.ID, Autonomy: store.AutonomyPolicy{OptimisticChaining: &o}}
		if got := isIssueBlocked(dep, edges, map[string]store.Issue{blk.ID: blk}, projs); got != tc.blocked {
			t.Errorf("blocker %s syre_changed=%v optimistic=%v: blocked = %v, want %v", tc.status, tc.syreChanged, tc.optimistic, got, tc.blocked)
		}
		if got := blockerSatisfied(blk, tc.optimistic); got == tc.blocked {
			t.Errorf("blockerSatisfied(%s, syre_changed=%v, optimistic=%v) = %v", tc.status, tc.syreChanged, tc.optimistic, got)
		}
	}
}
