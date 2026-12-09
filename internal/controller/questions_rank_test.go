package controller

import (
	"context"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/store"
)

func TestQuestionImpactStoreRoundTrip(t *testing.T) {
	t.Parallel()
	// Store round-trip (Create, Get, Update) + EffectiveImpact().
	cs := newChatServer(t)
	ctx := context.Background()
	q, err := cs.st.CreateQuestion(ctx, store.Question{
		ChatID:        "c1",
		Kind:          store.QuestionKindQuestion,
		Source:        store.QuestionSourceAskUser,
		Prompt:        "Schema change?",
		Impact:        store.QuestionImpactHigh,
		Reversibility: store.QuestionReversibilityHardToReverse,
		Blocks:        []string{"i1", "i2"},
		Status:        store.QuestionOpen,
	})
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	got, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatalf("GetQuestion: %v", err)
	}
	if got.Impact != store.QuestionImpactHigh || got.Reversibility != store.QuestionReversibilityHardToReverse {
		t.Fatalf("got impact=%q reversibility=%q, want high/hard_to_reverse", got.Impact, got.Reversibility)
	}
	if got.EffectiveImpact() != store.QuestionImpactHigh {
		t.Fatalf("EffectiveImpact = %q, want high", got.EffectiveImpact())
	}

	got.Impact = ""
	if err := cs.st.UpdateQuestion(ctx, got); err != nil {
		t.Fatalf("UpdateQuestion: %v", err)
	}
	updated, err := cs.st.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatalf("GetQuestion after update: %v", err)
	}
	if updated.Impact != "" || updated.EffectiveImpact() != store.QuestionImpactMedium {
		t.Fatalf("after clear: impact=%q effective=%q, want ''/medium", updated.Impact, updated.EffectiveImpact())
	}
}

func TestRankDerivedBlocksFromIssueDAG(t *testing.T) {
	t.Parallel()
	cs := newChatServer(t)
	ctx := context.Background()

	proj := store.Project{ID: "proj-dag-rank", Name: "dag-rank"}
	if err := cs.st.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	mkIssue := func(title string, status store.IssueStatus) store.Issue {
		t.Helper()
		tk, err := cs.st.CreateIssue(ctx, store.Issue{
			ProjectID: proj.ID,
			Kind:      store.IssueKindFeature,
			Title:     title,
			Status:    status,
		})
		if err != nil {
			t.Fatalf("CreateIssue %q: %v", title, err)
		}
		return tk
	}
	// DAG:
	//   tkA (running) blocks tkB (ready), tkC (backlog), tkDone (done), tkCanceled (canceled)
	//   tkB and tkC both block tkD (ready) -> diamond verifies transitive + deduplicated
	//   tkDone blocks tkBehindDone (ready) -> skipped because tkDone is already done
	//   tkLeaf (running) blocks nothing
	tkA := mkIssue("Root blocker", store.IssueStatusRunning)
	tkB := mkIssue("Direct downstream B", store.IssueStatusReady)
	tkC := mkIssue("Direct downstream C", store.IssueStatusBacklog)
	tkD := mkIssue("Transitive downstream D", store.IssueStatusReady)
	tkDone := mkIssue("Already done downstream", store.IssueStatusDone)
	tkCanceled := mkIssue("Canceled downstream", store.IssueStatusCanceled)
	tkBehindDone := mkIssue("Behind done downstream", store.IssueStatusReady)
	tkLeaf := mkIssue("Unblocking leaf issue", store.IssueStatusRunning)

	edges := [][2]string{
		{tkB.ID, tkA.ID},
		{tkC.ID, tkA.ID},
		{tkD.ID, tkB.ID},
		{tkD.ID, tkC.ID},
		{tkDone.ID, tkA.ID},
		{tkCanceled.ID, tkA.ID},
		{tkBehindDone.ID, tkDone.ID},
	}
	for _, e := range edges {
		if err := cs.st.AddIssueEdge(ctx, e[0], e[1]); err != nil {
			t.Fatalf("AddIssueEdge(%s blocked_by %s): %v", e[0], e[1], err)
		}
	}

	chatA := store.ChatSession{
		ID:      "chat-issue-a",
		Title:   "Chat A",
		Backend: store.ChatBackendAgent,
		Agent:   "codex",
		IssueID: tkA.ID,
	}
	if err := cs.st.CreateChatSession(ctx, chatA); err != nil {
		t.Fatalf("CreateChatSession A: %v", err)
	}
	chatLeaf := store.ChatSession{
		ID:      "chat-issue-leaf",
		Title:   "Chat Leaf",
		Backend: store.ChatBackendAgent,
		Agent:   "codex",
		IssueID: tkLeaf.ID,
	}
	if err := cs.st.CreateChatSession(ctx, chatLeaf); err != nil {
		t.Fatalf("CreateChatSession Leaf: %v", err)
	}

	// Ask an older question on the unblocking leaf issue first, with no manual blocks[].
	qLeaf, _, err := cs.h.questions.CreateOrReuse(ctx, chatLeaf, store.Question{
		ChatID: chatLeaf.ID,
		Kind:   store.QuestionKindQuestion,
		Source: store.QuestionSourceAskUser,
		Prompt: "Proceed with leaf refactor?",
	})
	if err != nil {
		t.Fatalf("createOrReuseQuestion leaf: %v", err)
	}
	qLeaf.BlockedSince = time.Now().Add(-30 * time.Minute)
	if err := cs.st.UpdateQuestion(ctx, qLeaf); err != nil {
		t.Fatalf("UpdateQuestion leaf: %v", err)
	}

	// Ask a younger, otherwise identical question on Issue A, with no manual blocks[].
	qA, _, err := cs.h.questions.CreateOrReuse(ctx, chatA, store.Question{
		ChatID: chatA.ID,
		Kind:   store.QuestionKindQuestion,
		Source: store.QuestionSourceAskUser,
		Prompt: "Proceed with root API shape?",
	})
	if err != nil {
		t.Fatalf("createOrReuseQuestion A: %v", err)
	}
	qA.BlockedSince = time.Now().Add(-1 * time.Minute)
	if err := cs.st.UpdateQuestion(ctx, qA); err != nil {
		t.Fatalf("UpdateQuestion A: %v", err)
	}

	wantBlocks := []string{
		"issue " + tkB.SID,
		"issue " + tkC.SID,
		"issue " + tkD.SID,
	}
	sort.Strings(wantBlocks)

	if !slices.Equal(qA.Blocks, wantBlocks) {
		t.Fatalf("qA.Blocks = %v, want %v", qA.Blocks, wantBlocks)
	}
	if len(qLeaf.Blocks) != 0 {
		t.Fatalf("qLeaf.Blocks = %v, want empty", qLeaf.Blocks)
	}

	// Queue must deterministically rank Issue A's question ahead of the older leaf question.
	views, err := cs.h.questions.Queue(ctx, false, "")
	if err != nil {
		t.Fatalf("questionQueue: %v", err)
	}
	if len(views) != 2 {
		t.Fatalf("got %d queued questions, want 2", len(views))
	}
	if views[0].ID != qA.ID || views[1].ID != qLeaf.ID {
		t.Fatalf("queue order = [%s, %s], want [%s (blocker), %s (leaf)]", views[0].ID, views[1].ID, qA.ID, qLeaf.ID)
	}

	// Also verify indirect binding via cs.TaskID -> task.IssueID (when cs.IssueID is empty).
	taskA := store.Task{
		ID:        "task-issue-a",
		ProjectID: proj.ID,
		IssueID:   tkA.ID,
		Prompt:    "Work on tkA",
		Status:    "running",
	}
	if err := cs.st.CreateTask(ctx, taskA); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	chatViaTask := store.ChatSession{
		ID:      "chat-via-task-a",
		Title:   "Chat via Task A",
		Backend: store.ChatBackendAgent,
		Agent:   "codex",
		TaskID:  taskA.ID,
	}
	if err := cs.st.CreateChatSession(ctx, chatViaTask); err != nil {
		t.Fatalf("CreateChatSession via task: %v", err)
	}
	qViaTask, _, err := cs.h.questions.CreateOrReuse(ctx, chatViaTask, store.Question{
		ChatID: chatViaTask.ID,
		Kind:   store.QuestionKindQuestion,
		Source: store.QuestionSourceAskUser,
		Prompt: "Confirm task-bound issue decision?",
	})
	if err != nil {
		t.Fatalf("createOrReuseQuestion via task: %v", err)
	}
	if !slices.Equal(qViaTask.Blocks, wantBlocks) {
		t.Fatalf("qViaTask.Blocks = %v, want %v", qViaTask.Blocks, wantBlocks)
	}
}
