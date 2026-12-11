package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/BryanSant/syre/internal/store"
)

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
