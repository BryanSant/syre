package controller

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// queueItems fetches GET /api/queue's items.
func queueItems(t *testing.T, cs *chatServer) []QueueItem {
	t.Helper()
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
	return resp.Items
}

// addQueueWorker adds a connected machine to the queue fixtures' fleet.
func addQueueWorker(t *testing.T, cs *chatServer, id, name string) store.Worker {
	t.Helper()
	wk := store.Worker{
		ID: id, Name: name, OS: "linux", Arch: "amd64", Isolation: "host",
		PermissionMode: protocol.PermissionFullAccess, Agents: []string{"claude", "codex"},
		Status: store.WorkerOnline, LastSeenAt: time.Now().UTC(),
	}
	if err := cs.st.UpsertWorker(context.Background(), wk); err != nil {
		t.Fatal(err)
	}
	cs.h.mu.Lock()
	cs.h.workers[wk.ID] = &workerConn{id: wk.ID}
	cs.h.mu.Unlock()
	t.Cleanup(func() {
		cs.h.mu.Lock()
		delete(cs.h.workers, wk.ID)
		cs.h.mu.Unlock()
	})
	return wk
}

// The preview rules out what the recovery policy rules out after a failed attempt, as
// the scheduler does: a switch_model_or_agent step moves the prediction off the agent
// and model that failed.
func TestQueuePreviewAppliesRecoveryExclusions(t *testing.T) {
	t.Parallel()
	cs, proj, repo, wk := setupQueueFixtures(t)
	ctx := context.Background()

	proj.RoutingPolicy = &store.RoutingPolicy{Stages: map[string][]store.RoutingRule{
		store.RoutingStageImplement: {{
			Name:     "claude-then-codex",
			Strategy: store.RoutingStrategyPriorityOrder,
			Pool: []store.RoutingEntry{
				{Agent: "claude", Model: "opus"},
				{Agent: "codex", Model: "gpt-5"},
			},
		}},
	}}
	proj.RecoveryPolicy = &store.RecoveryPolicy{Ladders: map[protocol.ErrorKind][]store.RecoveryStep{
		protocol.ErrKindAgentError: {{Action: store.RecoveryActionSwitchModelOrAgent}},
	}}
	if err := cs.st.UpdateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Retry elsewhere",
		Priority: "P1", Status: store.IssueStatusReady, Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	taskID := ids.UUID()
	if err := cs.st.CreateTask(ctx, store.Task{
		ID: taskID, WorkerID: wk.ID, Agent: "claude", Model: "opus",
		Workdir: "/work", Prompt: "go", Status: protocol.TaskStatusFailed, IssueID: tk.ID,
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := cs.st.UpsertAttempt(ctx, store.Attempt{
		IssueID: tk.ID, TaskID: taskID, Attempt: 1, WorkerID: wk.ID,
		Agent: "claude", Model: "opus", Status: store.AttemptFailed,
		FailureCategory: protocol.ErrKindAgentError, EndedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}

	items := queueItems(t, cs)
	if len(items) != 1 {
		t.Fatalf("queue = %+v, want 1 item", items)
	}
	if got := items[0]; got.PredictedAgent != "codex" || got.PredictedModel != "gpt-5" {
		t.Fatalf("prediction = %s/%s, want codex/gpt-5 (claude/opus failed and the policy switches)", got.PredictedAgent, got.PredictedModel)
	}
}

// Within one pass the preview tracks the machine an epic's work last went to, as the
// scheduler does: a sibling pinned elsewhere moves the epic, and the next sibling follows.
func TestQueuePreviewEpicAffinityFollowsTheLastPlacement(t *testing.T) {
	t.Parallel()
	cs, proj, repo, wk := setupQueueFixtures(t)
	other := addQueueWorker(t, cs, "w-dusk", "dusk")
	ctx := context.Background()

	epic, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindEpic, Title: "Epic", Priority: "P1", Status: store.IssueStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	mk := func(title, prio string) store.Issue {
		tk, err := cs.st.CreateIssue(ctx, store.Issue{
			ProjectID: proj.ID, ParentID: epic.ID, Kind: store.IssueKindFeature, Title: title,
			Priority: prio, Status: store.IssueStatusReady,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	first := mk("first", "P0")
	second := mk("second", "P1")
	third := mk("third", "P2")
	// The first runs on daybreak, the second can only run on dusk.
	if err := cs.st.SetIssueScope(ctx, first.ID, store.MachineTarget{Kind: store.TargetMachine, ID: wk.ID}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.SetIssueScope(ctx, second.ID, store.MachineTarget{Kind: store.TargetMachine, ID: other.ID}); err != nil {
		t.Fatal(err)
	}

	items := queueItems(t, cs)
	byID := map[string]QueueItem{}
	order := make([]string, 0, len(items))
	for _, it := range items {
		byID[it.IssueID] = it
		order = append(order, it.Title)
	}
	if len(items) != 3 || items[0].IssueID != first.ID || items[1].IssueID != second.ID || items[2].IssueID != third.ID {
		t.Fatalf("queue order = %v, want [first second third]", order)
	}
	if got := byID[first.ID].PredictedMachineID; got != wk.ID {
		t.Fatalf("first predicted on %q, want %q", got, wk.ID)
	}
	if got := byID[second.ID].PredictedMachineID; got != other.ID {
		t.Fatalf("second predicted on %q, want %q", got, other.ID)
	}
	if got := byID[third.ID].PredictedMachineID; got != other.ID {
		t.Fatalf("third predicted on %q, want %q (the epic's work last went there)", got, other.ID)
	}
}

// The preview's "no eligible machine" detail names the machines the issue's Run on
// leaves out, as the scheduler's placement log does.
func TestQueuePreviewNoEligibleMachineNamesRunOn(t *testing.T) {
	t.Parallel()
	cs, proj, repo, _ := setupQueueFixtures(t)
	ctx := context.Background()
	// An offline machine the Run on names: no connected machine is in scope.
	if err := cs.st.UpsertWorker(ctx, store.Worker{ID: "w-off", Name: "off", OS: "linux", Arch: "amd64", Status: store.WorkerOffline}); err != nil {
		t.Fatal(err)
	}
	tk, err := cs.st.CreateIssue(ctx, store.Issue{
		ProjectID: proj.ID, Kind: store.IssueKindFeature, Title: "Only off", Priority: "P1", Status: store.IssueStatusReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.st.PutIssueRepoBinding(ctx, store.IssueRepoBinding{IssueID: tk.ID, RepoID: repo.ID}); err != nil {
		t.Fatal(err)
	}
	if err := cs.st.SetIssueScope(ctx, tk.ID, store.MachineTarget{Kind: store.TargetMachine, ID: "w-off"}); err != nil {
		t.Fatal(err)
	}

	items := queueItems(t, cs)
	if len(items) != 1 {
		t.Fatalf("queue = %+v, want 1 item", items)
	}
	got := items[0]
	if got.WaitReason != QueueWaitNoEligibleMachine || !strings.Contains(got.WaitDetail, "daybreak: user scope (issue: ") {
		t.Fatalf("wait = %q %q, want no eligible machine naming daybreak's Run on refusal", got.WaitReason, got.WaitDetail)
	}
}
