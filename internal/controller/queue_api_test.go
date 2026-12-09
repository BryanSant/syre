package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

func doQueueJSON(t *testing.T, srv http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.MarshalWrite(&buf, body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	return rr
}

func setupQueueFixtures(t *testing.T) (*chatServer, store.Project, store.Repo, store.Worker) {
	t.Helper()
	cs := newChatServer(t)
	ctx := context.Background()

	proj := store.Project{
		ID:        "proj-pipe",
		Name:      "QueueApp",
		Autopilot: true,
		CreatedAt: time.Now().UTC(),
	}
	if err := cs.st.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	repo := store.Repo{
		ID:            "repo-pipe",
		ProjectIDs:    []string{proj.ID},
		Name:          "app",
		RemoteURL:     "https://github.com/example/app.git",
		DefaultBranch: "main",
		CreatedAt:     time.Now().UTC(),
	}
	if err := cs.st.CreateRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	wk := store.Worker{
		ID:             "w-daybreak",
		Name:           "daybreak",
		OS:             "linux",
		Arch:           "amd64",
		Isolation:      "host",
		PermissionMode: protocol.PermissionFullAccess,
		Agents:         []string{"claude", "codex"},
		Status:         store.WorkerOnline,
		LastSeenAt:     time.Now().UTC(),
	}
	if err := cs.st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	// Mark worker connected in hub so schedulableWorkers sees it, and remove before Shutdown.
	cs.h.mu.Lock()
	cs.h.workers[wk.ID] = &workerConn{id: wk.ID}
	cs.h.mu.Unlock()
	t.Cleanup(func() {
		cs.h.mu.Lock()
		delete(cs.h.workers, wk.ID)
		cs.h.mu.Unlock()
	})

	if err := cs.st.SetSettings(ctx, map[string]string{"default_agent": "claude", "default_model": "opus"}); err != nil {
		t.Fatal(err)
	}
	return cs, proj, repo, wk
}

func TestQueueQueueOrderingAndPlacementPreview(t *testing.T) {
	t.Parallel()
	cs, proj, repo, wk := setupQueueFixtures(t)
	ctx := context.Background()

	// Create an in-progress epic with one running sibling and one ready sibling,
	// plus a higher-priority standalone issue and a blocked issue.
	epic, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindEpic,
		Title:     "Active Epic",
		Priority:  "P2",
		Status:    store.IssueStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	tkEpicChild, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		ParentID:  epic.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Finish epic step 2",
		Priority:  "P2",
		Status:    store.IssueStatusReady,
		Attempt:   1, // re-queued after a prior attempt
	})
	if err != nil {
		t.Fatal(err)
	}
	tkSolo, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindBug,
		Title:     "Standalone P0 bug",
		Priority:  "P0",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	tkBlocked, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Blocked follow-up",
		Priority:  "P0",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range []store.Issue{tkEpicChild, tkSolo, tkBlocked} {
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cs.st.AddIssueEdge(ctx, tkBlocked.ID, tkSolo.ID); err != nil {
		t.Fatal(err)
	}

	rr := doQueueJSON(t, cs.srv, http.MethodGet, "/api/queue", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/queue status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Items []QueueItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("queue len = %d, want 2 (blocked & container excluded): %+v", len(resp.Items), resp.Items)
	}
	// Default dispatch_unit=epic puts the in-progress epic's child ahead of standalone P0.
	if resp.Items[0].IssueID != tkEpicChild.ID || resp.Items[1].IssueID != tkSolo.ID {
		t.Fatalf("queue order = [%s, %s], want [%s, %s]", resp.Items[0].IssueID, resp.Items[1].IssueID, tkEpicChild.ID, tkSolo.ID)
	}
	first := resp.Items[0]
	if !first.Requeued || first.Attempt != 1 {
		t.Fatalf("expected first item requeued=true attempt=1, got %+v", first)
	}
	if first.EpicID != epic.ID || first.EpicTitle != epic.Title {
		t.Fatalf("expected epic metadata on first item, got %+v", first)
	}
	if first.PredictedMachine != wk.Name || first.PredictedAgent != "claude" || first.PredictedModel != "opus" {
		t.Fatalf("unexpected placement preview: machine=%q agent=%q model=%q", first.PredictedMachine, first.PredictedAgent, first.PredictedModel)
	}
	if first.WaitReason != "" {
		t.Fatalf("expected empty wait_reason for ready unheld issue, got %q", first.WaitReason)
	}
}

func TestQueueQueueWaitForResetPreview(t *testing.T) {
	t.Parallel()
	cs, proj, repo, _ := setupQueueFixtures(t)
	ctx := context.Background()

	// Configure a routing policy with on_exhaustion: wait_for_reset on claude.
	resetAt := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	policy := &store.RoutingPolicy{
		Stages: map[string][]store.RoutingRule{
			store.RoutingStageImplement: {
				{
					Name:         "prefer-claude",
					Strategy:     store.RoutingStrategyPriorityOrder,
					OnExhaustion: store.RoutingOnExhaustionWaitForReset,
					Pool: []store.RoutingEntry{
						{Agent: "claude", Model: "opus", Effort: "high"},
						{Agent: "codex", Model: "gpt-5", Effort: "medium"},
					},
				},
			},
		},
	}
	proj.RoutingPolicy = policy
	if err := cs.st.UpdateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	// Mark claude exhausted with a future reset time via a provider.disable directive.
	if _, err := cs.st.CreateDirective(ctx, store.Directive{
		Kind:       store.DirectiveProviderDisable,
		Target:     "claude",
		Until:      &resetAt,
		Provenance: "system",
		Reason:     "5h usage window exhausted",
		CreatedAt:  time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Needs Claude Opus",
		Priority:  "P1",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	rr := doQueueJSON(t, cs.srv, http.MethodGet, "/api/queue", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/queue status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Items []QueueItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(resp.Items))
	}
	got := resp.Items[0]
	if got.WaitReason != "wait_for_reset" {
		t.Fatalf("wait_reason = %q, want wait_for_reset (detail=%q)", got.WaitReason, got.WaitDetail)
	}
	if got.PredictedAgent != "claude" || got.PredictedModel != "opus" || got.PredictedEffort != "high" {
		t.Fatalf("expected blocked entry prediction claude/opus/high, got %q/%q/%q", got.PredictedAgent, got.PredictedModel, got.PredictedEffort)
	}
}

func TestQueueReorderBumpAndExplicitOrder(t *testing.T) {
	t.Parallel()
	cs, proj, repo, _ := setupQueueFixtures(t)
	ctx := context.Background()

	t1, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "First P0", Priority: "P0", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Second P1", Priority: "P1", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	t3, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Third P3", Priority: "P3", Status: store.IssueStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range []store.Issue{t1, t2, t3} {
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
	}

	// Bump P3 issue (t3) to top.
	rr := doQueueJSON(t, cs.srv, http.MethodPost, "/api/queue/reorder", map[string]any{"bump_issue_id": t3.SID})
	if rr.Code != http.StatusOK {
		t.Fatalf("bump status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		OK    bool        `json:"ok"`
		Items []QueueItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 3 || resp.Items[0].IssueID != t3.ID || resp.Items[0].QueueRank != 1 {
		t.Fatalf("after bump t3, got %+v", resp.Items)
	}

	// Bump t2 to top -> t2=1, t3=2, t1=0 (unpinned).
	rr = doQueueJSON(t, cs.srv, http.MethodPost, "/api/queue/reorder", map[string]any{"bump_issue_id": t2.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("bump2 status=%d body=%s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	gotIDs := []string{resp.Items[0].IssueID, resp.Items[1].IssueID, resp.Items[2].IssueID}
	wantIDs := []string{t2.ID, t3.ID, t1.ID}
	if strings.Join(gotIDs, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("order after second bump = %v, want %v", gotIDs, wantIDs)
	}

	// Explicit reorder: [t1, t3, t2].
	rr = doQueueJSON(t, cs.srv, http.MethodPost, "/api/queue/reorder", map[string]any{"issue_ids": []string{t1.ID, t3.ID, t2.ID}})
	if rr.Code != http.StatusOK {
		t.Fatalf("explicit reorder status=%d body=%s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	gotIDs = []string{resp.Items[0].IssueID, resp.Items[1].IssueID, resp.Items[2].IssueID}
	wantIDs = []string{t1.ID, t3.ID, t2.ID}
	if strings.Join(gotIDs, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("order after explicit reorder = %v, want %v", gotIDs, wantIDs)
	}

	// Clear pin on t1 -> t3 (rank 2), t2 (rank 3), then t1 (unpinned).
	rr = doQueueJSON(t, cs.srv, http.MethodPost, "/api/queue/reorder", map[string]any{"clear_issue_id": t1.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("clear pin status=%d body=%s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Items[2].IssueID != t1.ID || resp.Items[2].QueueRank != 0 {
		t.Fatalf("expected t1 unpinned at end, got %+v", resp.Items)
	}
}

// A reorder naming an unknown issue changes nothing (it used to re-rank the ids before
// it), and one naming only some pinned issues moves the others after them, so no two
// ready issues share a rank.
func TestQueueReorderIsAtomicAndKeepsRanksDistinct(t *testing.T) {
	t.Parallel()
	cs, proj, _, _ := setupQueueFixtures(t)
	ctx := context.Background()
	var issues []store.Issue
	for i, title := range []string{"a", "b", "c"} {
		tk, err := cs.st.CreateIssue(ctx, store.Issue{ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: title, Status: store.IssueStatusReady, QueueRank: i + 1})
		if err != nil {
			t.Fatal(err)
		}
		issues = append(issues, tk)
	}
	c := issues[2]
	ranks := func() []int {
		var out []int
		for _, tk := range issues {
			got, _ := cs.st.GetIssue(ctx, tk.ID)
			out = append(out, got.QueueRank)
		}
		return out
	}

	rr := doQueueJSON(t, cs.srv, http.MethodPost, "/api/queue/reorder", map[string]any{"issue_ids": []string{c.ID, "no-such-issue"}})
	if rr.Code != http.StatusNotFound {
		t.Fatalf("reorder with an unknown id: status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := ranks(); !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("ranks after a refused reorder = %v, want unchanged [1 2 3]", got)
	}

	rr = doQueueJSON(t, cs.srv, http.MethodPost, "/api/queue/reorder", map[string]any{"issue_ids": []string{c.ID}})
	if rr.Code != http.StatusOK {
		t.Fatalf("reorder: status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := ranks(); !slices.Equal(got, []int{2, 3, 1}) {
		t.Fatalf("ranks of a, b, c after pinning c first = %v, want [2 3 1]", got)
	}
}

func TestQueueIssueHoldAndResume(t *testing.T) {
	t.Parallel()
	cs, proj, repo, wk := setupQueueFixtures(t)
	ctx := context.Background()

	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Hold me before pickup",
		Priority:  "P1",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	// Place an issue hold via POST /api/holds.
	rr := doQueueJSON(t, cs.srv, http.MethodPost, "/api/holds", map[string]any{
		"issue_id": tk.SID,
		"note":     "waiting for design sign-off",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/holds status=%d body=%s", rr.Code, rr.Body.String())
	}
	var hd store.Hold
	if err := json.Unmarshal(rr.Body.Bytes(), &hd); err != nil {
		t.Fatal(err)
	}
	if hd.ScopeKind != store.HoldScopeIssue || hd.IssueID != tk.ID {
		t.Fatalf("unexpected hold: %+v", hd)
	}

	// Scheduler cannot list or claim a held issue.
	disp, err := cs.st.ListDispatchableIssues(ctx, proj.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(disp) != 0 {
		t.Fatalf("expected 0 dispatchable issues while held, got %d", len(disp))
	}
	_, claimed, err := cs.st.ClaimIssue(ctx, tk.ID, wk.ID, "task-1", time.Now().UTC(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatalf("ClaimIssue succeeded on held issue")
	}

	// The queue still surfaces the held issue with held=true and wait_reason="held".
	rr = doQueueJSON(t, cs.srv, http.MethodGet, "/api/queue", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/queue status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Items []QueueItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || !resp.Items[0].Held || resp.Items[0].HoldID != hd.ID || resp.Items[0].WaitReason != "held" {
		t.Fatalf("expected held item in the queue, got %+v", resp.Items)
	}

	// Release hold -> issue becomes dispatchable again. The release kicks the scheduler,
	// which would claim the issue for the connected machine itself: it waits (on the
	// placement lock) until the test has claimed it.
	cs.h.schedMu.Lock()
	unlockSched := sync.OnceFunc(cs.h.schedMu.Unlock)
	defer unlockSched()
	rr = doQueueJSON(t, cs.srv, http.MethodPost, "/api/holds/"+hd.ID+"/release", map[string]any{"note": "approved"})
	if rr.Code != http.StatusOK {
		t.Fatalf("release hold status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = doQueueJSON(t, cs.srv, http.MethodGet, "/api/queue", nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Held || resp.Items[0].WaitReason != "" {
		t.Fatalf("expected unheld item after release, got %+v", resp.Items)
	}
	_, claimed, err = cs.st.ClaimIssue(ctx, tk.ID, wk.ID, "task-1", time.Now().UTC(), 10*time.Minute)
	unlockSched()
	if err != nil || !claimed {
		t.Fatalf("ClaimIssue after release failed: claimed=%v err=%v", claimed, err)
	}
}

func TestQueueSteerAndPacketSteeringNote(t *testing.T) {
	t.Parallel()
	cs, proj, repo, _ := setupQueueFixtures(t)
	ctx := context.Background()

	// Add a second Windows worker to verify OS/machine steering updates predicted placement.
	winWk := store.Worker{
		ID:             "w-winbox",
		Name:           "winbox",
		OS:             "windows",
		Arch:           "amd64",
		Isolation:      "host",
		PermissionMode: protocol.PermissionFullAccess,
		Agents:         []string{"codex", "claude"},
		Status:         store.WorkerOnline,
		LastSeenAt:     time.Now().UTC(),
	}
	if err := cs.st.UpsertWorker(ctx, winWk); err != nil {
		t.Fatal(err)
	}
	cs.h.mu.Lock()
	cs.h.workers[winWk.ID] = &workerConn{id: winWk.ID}
	cs.h.mu.Unlock()
	t.Cleanup(func() {
		cs.h.mu.Lock()
		delete(cs.h.workers, winWk.ID)
		cs.h.mu.Unlock()
	})

	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID,
		Kind:      store.IssueKindFeature,
		Title:     "Cross-platform packaging",
		Body:      "Build installers.",
		Priority:  "P1",
		Status:    store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	// Pre-flight steer via POST /api/issues/{id}/steer.
	rr := doQueueJSON(t, cs.srv, http.MethodPost, "/api/issues/"+tk.SID+"/steer", map[string]any{
		"agent":         "codex",
		"model":         "gpt-5.2",
		"effort":        "high",
		"os":            "windows",
		"machine":       "winbox",
		"steering_note": "Build and test on Windows; use Fable 5.2",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/issues/{id}/steer status=%d body=%s", rr.Code, rr.Body.String())
	}
	var updated store.Issue
	if err := json.Unmarshal(rr.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Hints.Agent != "codex" || updated.Hints.Model != "gpt-5.2" || updated.Hints.Effort != "high" ||
		updated.Hints.OS != "windows" || updated.Hints.Machine != "winbox" ||
		updated.SteeringNote != "Build and test on Windows; use Fable 5.2" {
		t.Fatalf("unexpected steered issue: %+v", updated)
	}

	// Queue preview reflects the steered placement and steering note.
	rr = doQueueJSON(t, cs.srv, http.MethodGet, "/api/queue", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/queue status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Items []QueueItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("expected 1 queue item, got %d", len(resp.Items))
	}
	got := resp.Items[0]
	if got.PredictedMachine != "winbox" || got.PredictedOS != "windows" ||
		got.PredictedAgent != "codex" || got.PredictedModel != "gpt-5.2" || got.PredictedEffort != "high" ||
		got.SteeringNote != "Build and test on Windows; use Fable 5.2" {
		t.Fatalf("unexpected steered preview: %+v", got)
	}

	// CompileDispatchPacket includes SteeringNote prominently in the packet and prompt.
	pkt, err := cs.h.CompileDispatchPacket(ctx, tk.ID, PacketOptions{WorkerID: winWk.ID})
	if err != nil {
		t.Fatal(err)
	}
	if pkt.SteeringNote != "Build and test on Windows; use Fable 5.2" {
		t.Fatalf("pkt.SteeringNote = %q, want steering note", pkt.SteeringNote)
	}
	prompt := FormatDispatchPrompt(pkt)
	if !strings.Contains(prompt, "steering: Build and test on Windows; use Fable 5.2") {
		t.Fatalf("expected steering line in compiled dispatch prompt, got:\n%s", prompt)
	}
}
