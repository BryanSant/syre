package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

func TestWorkerArtifactToolsScopedPutListGet(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()

	if err := th.h.store.CreateProject(ctx, store.Project{ID: "p-1", SID: "p-1", Name: "Alpha"}); err != nil {
		t.Fatalf("create p-1: %v", err)
	}
	if err := th.h.store.CreateProject(ctx, store.Project{ID: "p-2", SID: "p-2", Name: "Beta"}); err != nil {
		t.Fatalf("create p-2: %v", err)
	}
	if err := th.h.store.CreateChatSession(ctx, store.ChatSession{
		ID: "chat-1", SID: "c-1", Backend: store.ChatBackendAgent, ProjectID: "p-1", IssueID: "i-1",
	}); err != nil {
		t.Fatalf("create chat-1: %v", err)
	}
	if err := th.h.store.CreateChatSession(ctx, store.ChatSession{
		ID: "chat-2", SID: "c-2", Backend: store.ChatBackendAgent, ProjectID: "p-2", IssueID: "i-2",
	}); err != nil {
		t.Fatalf("create chat-2: %v", err)
	}

	w1 := workerServiceTools{h: th.h, chatID: "chat-1"}
	w2 := workerServiceTools{h: th.h, chatID: "chat-2"}

	// Upload an artifact in chat-1 (project p-1).
	putRes, _, err := w1.artifactPut(ctx, nil, artifactPutInput{
		Name:    "bench.json",
		Content: `{"ops_per_sec": 42000}`,
	})
	if err != nil {
		t.Fatalf("artifactPut: %v", err)
	}
	if putRes == nil || len(putRes.Content) == 0 {
		t.Fatal("expected non-empty MCP result from artifactPut")
	}

	// Verify blob.Referrer tracks the uploaded digest.
	refs, err := th.h.workArtifacts.ReferencedDigests(ctx)
	if err != nil || len(refs) != 1 {
		t.Fatalf("ReferencedDigests = %v (err=%v), want 1 digest", refs, err)
	}

	// chat-1 can read its own artifact by name.
	getRes, _, err := w1.artifactGet(ctx, nil, artifactGetInput{Name: "bench.json"})
	if err != nil {
		t.Fatalf("artifactGet in same scope: %v", err)
	}
	if getRes == nil || len(getRes.Content) == 0 {
		t.Fatal("expected non-empty content from artifactGet")
	}

	// chat-2 (different project) MUST NOT see or read chat-1's artifact.
	if _, _, err := w2.artifactGet(ctx, nil, artifactGetInput{Name: "bench.json"}); err == nil {
		t.Fatal("expected cross-project artifactGet to be denied/not found")
	}
	listW2 := th.h.workArtifacts.List("p-2", "")
	if len(listW2) != 0 {
		t.Fatalf("cross-project list = %+v, want empty", listW2)
	}
}

func TestWorkerForgeStatusValidation(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()

	if err := th.h.store.CreateChatSession(ctx, store.ChatSession{
		ID: "chat-f1", SID: "c-f1", Backend: store.ChatBackendAgent, ProjectID: "p-1",
	}); err != nil {
		t.Fatalf("create chat: %v", err)
	}
	w := workerServiceTools{h: th.h, chatID: "chat-f1"}

	// Invalid view rejected.
	if _, _, err := w.forgeStatus(ctx, nil, forgeStatusInput{View: "invalid"}); err == nil {
		t.Fatal("expected error for invalid forge_status view")
	}
	// view=pr succeeds with empty list when no PR exists yet.
	res, _, err := w.forgeStatus(ctx, nil, forgeStatusInput{View: ForgeViewPR})
	if err != nil {
		t.Fatalf("forgeStatus view=pr: %v", err)
	}
	if res == nil || len(res.Content) == 0 {
		t.Fatal("expected non-empty result from forgeStatus view=pr")
	}
	// view=checks requires sha.
	if _, _, err := w.forgeStatus(ctx, nil, forgeStatusInput{View: ForgeViewChecks}); err == nil || !strings.Contains(err.Error(), "sha") {
		t.Fatalf("expected sha required error, got: %v", err)
	}
}
