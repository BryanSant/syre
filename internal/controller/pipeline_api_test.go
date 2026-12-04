package controller

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

func doPipelineJSON(t *testing.T, srv http.Handler, method, path string, body any) *httptest.ResponseRecorder {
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

func setupPipelineFixtures(t *testing.T) (*chatServer, store.Project, store.Repo, store.Worker) {
	t.Helper()
	cs := newChatServer(t)
	ctx := context.Background()

	proj := store.Project{
		ID:        "proj-pipe",
		Name:      "PipelineApp",
		Autopilot: true,
		CreatedAt: time.Now().UTC(),
	}
	if err := cs.st.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	repo := store.Repo{
		ID:            "repo-pipe",
		ProjectID:     proj.ID,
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
		PermissionMode: store.PermissionFullAccess,
		Agents:         []string{"claude", "codex"},
		MaxConcurrent:  4,
		Status:         "online",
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

func TestPipelineQueueOrderingAndPlacementPreview(t *testing.T) {
	t.Parallel()
	cs, proj, repo, wk := setupPipelineFixtures(t)
	ctx := context.Background()

	// Create an in-progress epic with one running sibling and one ready sibling,
	// plus a higher-priority standalone ticket and a blocked ticket.
	epic, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		Kind:      store.TicketKindEpic,
		Title:     "Active Epic",
		Priority:  "P2",
		Status:    store.TicketStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	tkEpicChild, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		ParentID:  epic.ID,
		Kind:      store.TicketKindFeature,
		Title:     "Finish epic step 2",
		Priority:  "P2",
		Status:    store.TicketStatusReady,
		Attempt:   1, // re-queued after a prior attempt
	})
	if err != nil {
		t.Fatal(err)
	}
	tkSolo, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		Kind:      store.TicketKindBug,
		Title:     "Standalone P0 bug",
		Priority:  "P0",
		Status:    store.TicketStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	tkBlocked, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		Kind:      store.TicketKindFeature,
		Title:     "Blocked follow-up",
		Priority:  "P0",
		Status:    store.TicketStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range []store.Ticket{tkEpicChild, tkSolo, tkBlocked} {
		if err := cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cs.st.AddTicketEdge(ctx, tkBlocked.ID, tkSolo.ID); err != nil {
		t.Fatal(err)
	}

	rr := doPipelineJSON(t, cs.srv, http.MethodGet, "/api/pipeline/queue", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/pipeline/queue status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Items []PipelineQueueItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("queue len = %d, want 2 (blocked & container excluded): %+v", len(resp.Items), resp.Items)
	}
	// Default dispatch_unit=epic puts the in-progress epic's child ahead of standalone P0.
	if resp.Items[0].TicketID != tkEpicChild.ID || resp.Items[1].TicketID != tkSolo.ID {
		t.Fatalf("queue order = [%s, %s], want [%s, %s]", resp.Items[0].TicketID, resp.Items[1].TicketID, tkEpicChild.ID, tkSolo.ID)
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
		t.Fatalf("expected empty wait_reason for ready unheld ticket, got %q", first.WaitReason)
	}
}

func TestPipelineQueueWaitForResetPreview(t *testing.T) {
	t.Parallel()
	cs, proj, repo, _ := setupPipelineFixtures(t)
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

	tk, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		Kind:      store.TicketKindFeature,
		Title:     "Needs Claude Opus",
		Priority:  "P1",
		Status:    store.TicketStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	rr := doPipelineJSON(t, cs.srv, http.MethodGet, "/api/pipeline/queue", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/pipeline/queue status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Items []PipelineQueueItem `json:"items"`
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

func TestPipelineReorderBumpAndExplicitOrder(t *testing.T) {
	t.Parallel()
	cs, proj, repo, _ := setupPipelineFixtures(t)
	ctx := context.Background()

	t1, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: proj.ID, Kind: store.TicketKindFeature, Title: "First P0", Priority: "P0", Status: store.TicketStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: proj.ID, Kind: store.TicketKindFeature, Title: "Second P1", Priority: "P1", Status: store.TicketStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	t3, err := cs.st.CreateTicket(ctx, store.Ticket{ProjectID: proj.ID, Kind: store.TicketKindFeature, Title: "Third P3", Priority: "P3", Status: store.TicketStatusReady})
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range []store.Ticket{t1, t2, t3} {
		if err := cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
	}

	// Bump P3 ticket (t3) to top.
	rr := doPipelineJSON(t, cs.srv, http.MethodPost, "/api/pipeline/reorder", map[string]any{"bump_ticket_id": t3.SID})
	if rr.Code != http.StatusOK {
		t.Fatalf("bump status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		OK    bool                `json:"ok"`
		Items []PipelineQueueItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 3 || resp.Items[0].TicketID != t3.ID || resp.Items[0].QueueRank != 1 {
		t.Fatalf("after bump t3, got %+v", resp.Items)
	}

	// Bump t2 to top -> t2=1, t3=2, t1=0 (unpinned).
	rr = doPipelineJSON(t, cs.srv, http.MethodPost, "/api/pipeline/reorder", map[string]any{"bump_ticket_id": t2.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("bump2 status=%d body=%s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	gotIDs := []string{resp.Items[0].TicketID, resp.Items[1].TicketID, resp.Items[2].TicketID}
	wantIDs := []string{t2.ID, t3.ID, t1.ID}
	if strings.Join(gotIDs, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("order after second bump = %v, want %v", gotIDs, wantIDs)
	}

	// Explicit reorder: [t1, t3, t2].
	rr = doPipelineJSON(t, cs.srv, http.MethodPost, "/api/pipeline/reorder", map[string]any{"ticket_ids": []string{t1.ID, t3.ID, t2.ID}})
	if rr.Code != http.StatusOK {
		t.Fatalf("explicit reorder status=%d body=%s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	gotIDs = []string{resp.Items[0].TicketID, resp.Items[1].TicketID, resp.Items[2].TicketID}
	wantIDs = []string{t1.ID, t3.ID, t2.ID}
	if strings.Join(gotIDs, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("order after explicit reorder = %v, want %v", gotIDs, wantIDs)
	}

	// Clear pin on t1 -> t3 (rank 2), t2 (rank 3), then t1 (unpinned).
	rr = doPipelineJSON(t, cs.srv, http.MethodPost, "/api/pipeline/reorder", map[string]any{"clear_ticket_id": t1.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("clear pin status=%d body=%s", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Items[2].TicketID != t1.ID || resp.Items[2].QueueRank != 0 {
		t.Fatalf("expected t1 unpinned at end, got %+v", resp.Items)
	}
}

func TestPipelineTicketHoldAndResume(t *testing.T) {
	t.Parallel()
	cs, proj, repo, wk := setupPipelineFixtures(t)
	ctx := context.Background()

	tk, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		Kind:      store.TicketKindFeature,
		Title:     "Hold me before pickup",
		Priority:  "P1",
		Status:    store.TicketStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	// Place a ticket hold via POST /api/holds.
	rr := doPipelineJSON(t, cs.srv, http.MethodPost, "/api/holds", map[string]any{
		"ticket_id": tk.SID,
		"note":      "waiting for design sign-off",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/holds status=%d body=%s", rr.Code, rr.Body.String())
	}
	var hd store.Hold
	if err := json.Unmarshal(rr.Body.Bytes(), &hd); err != nil {
		t.Fatal(err)
	}
	if hd.ScopeKind != store.HoldScopeTicket || hd.TicketID != tk.ID {
		t.Fatalf("unexpected hold: %+v", hd)
	}

	// Scheduler cannot list or claim a held ticket.
	disp, err := cs.st.ListDispatchableTickets(ctx, proj.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(disp) != 0 {
		t.Fatalf("expected 0 dispatchable tickets while held, got %d", len(disp))
	}
	_, claimed, err := cs.st.ClaimTicket(ctx, tk.ID, wk.ID, "task-1", time.Now().UTC(), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if claimed {
		t.Fatalf("ClaimTicket succeeded on held ticket")
	}

	// Pipeline queue still surfaces the held ticket with held=true and wait_reason="held".
	rr = doPipelineJSON(t, cs.srv, http.MethodGet, "/api/pipeline/queue", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/pipeline/queue status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Items []PipelineQueueItem `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || !resp.Items[0].Held || resp.Items[0].HoldID != hd.ID || resp.Items[0].WaitReason != "held" {
		t.Fatalf("expected held item in pipeline queue, got %+v", resp.Items)
	}

	// Release hold -> ticket becomes dispatchable again.
	rr = doPipelineJSON(t, cs.srv, http.MethodPost, "/api/holds/"+hd.ID+"/release", map[string]any{"note": "approved"})
	if rr.Code != http.StatusOK {
		t.Fatalf("release hold status=%d body=%s", rr.Code, rr.Body.String())
	}
	rr = doPipelineJSON(t, cs.srv, http.MethodGet, "/api/pipeline/queue", nil)
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || resp.Items[0].Held || resp.Items[0].WaitReason != "" {
		t.Fatalf("expected unheld item after release, got %+v", resp.Items)
	}
	_, claimed, err = cs.st.ClaimTicket(ctx, tk.ID, wk.ID, "task-1", time.Now().UTC(), 10*time.Minute)
	if err != nil || !claimed {
		t.Fatalf("ClaimTicket after release failed: claimed=%v err=%v", claimed, err)
	}
}

func TestPipelineSteerAndPacketSteeringNote(t *testing.T) {
	t.Parallel()
	cs, proj, repo, _ := setupPipelineFixtures(t)
	ctx := context.Background()

	// Add a second Windows worker to verify OS/machine steering updates predicted placement.
	winWk := store.Worker{
		ID:             "w-winbox",
		Name:           "winbox",
		OS:             "windows",
		Arch:           "amd64",
		Isolation:      "host",
		PermissionMode: store.PermissionFullAccess,
		Agents:         []string{"codex", "claude"},
		MaxConcurrent:  4,
		Status:         "online",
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

	tk, err := cs.st.CreateTicket(ctx, store.Ticket{
		ProjectID: proj.ID,
		Kind:      store.TicketKindFeature,
		Title:     "Cross-platform packaging",
		Body:      "Build installers.",
		Priority:  "P1",
		Status:    store.TicketStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutTicketRepoBinding(ctx, store.TicketRepoBinding{TicketID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}

	// Pre-flight steer via POST /api/tickets/{id}/steer.
	rr := doPipelineJSON(t, cs.srv, http.MethodPost, "/api/tickets/"+tk.SID+"/steer", map[string]any{
		"agent":         "codex",
		"model":         "gpt-5.2",
		"effort":        "high",
		"os":            "windows",
		"machine":       "winbox",
		"steering_note": "Build and test on Windows; use Fable 5.2",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/tickets/{id}/steer status=%d body=%s", rr.Code, rr.Body.String())
	}
	var updated store.Ticket
	if err := json.Unmarshal(rr.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Hints.Agent != "codex" || updated.Hints.Model != "gpt-5.2" || updated.Hints.Effort != "high" ||
		updated.Hints.OS != "windows" || updated.Hints.Machine != "winbox" ||
		updated.SteeringNote != "Build and test on Windows; use Fable 5.2" {
		t.Fatalf("unexpected steered ticket: %+v", updated)
	}

	// Queue preview reflects the steered placement and steering note.
	rr = doPipelineJSON(t, cs.srv, http.MethodGet, "/api/pipeline/queue", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/pipeline/queue status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Items []PipelineQueueItem `json:"items"`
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
