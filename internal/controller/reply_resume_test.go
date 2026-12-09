package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BryanSant/syre/internal/fleetapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// reply resume=true sends with the session as resumed: it used to send the suspended
// copy it read first, which sendAgentChat refuses as suspended.
func TestReplyResumeSendsTheResumedSession(t *testing.T) {
	th := newTestHub(t)
	ctx := context.Background()
	upsertBox(t, th.st, "w1", "box")
	now := time.Now().UTC()
	if err := th.st.CreateChatSession(ctx, store.ChatSession{
		ID: "chat-susp", Backend: store.ChatBackendAgent, WorkerID: "w1", Agent: "mock",
		Status: protocol.ChatStatusSuspended, SuspendedBy: store.SuspendedByUser, SuspendedPrev: protocol.ChatStatusIdle,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	yes := func(context.Context, string) error { return nil }
	_, err := th.svc.Reply(ctx, fleetapi.ReplyInput{Target: "chat-susp", Message: "carry on", Resume: true}, yes)
	// No machine is connected, so the send itself fails, but not as suspended.
	if err == nil || strings.Contains(err.Error(), "suspended") {
		t.Fatalf("reply resume=true: err = %v, want a send error that is not the suspended refusal", err)
	}
}
