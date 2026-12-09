package cause

import (
	"context"
	"testing"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/store"
)

// TestFromPrecedence checks the order From derives a cause in: an explicit cause, then
// the agent chat the request came from, then the audit actor and its path.
func TestFromPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if c := From(ctx); c.Actor != store.ActorSystem {
		t.Fatalf("no caller: %+v", c)
	}
	user := audit.WithActor(ctx, "alice", audit.SourceCLI)
	if c := From(user); c.Actor != store.ActorUser || c.Source != store.SourceCLI || c.ActorID != "alice" {
		t.Fatalf("CLI user: %+v", c)
	}
	chat := WithChatOrigin(user, "chat-1", true)
	if c := From(chat); c.Actor != store.ActorOrchestrator || c.ActorID != "chat-1" {
		t.Fatalf("orchestrator chat: %+v", c)
	}
	if c := From(With(chat, Scheduler)); c != Scheduler {
		t.Fatalf("explicit cause: %+v", c)
	}
	if c := From(audit.WithActor(ctx, "agent-chat:c2", audit.SourceMCP)); c.Actor != store.ActorAgent || c.ActorID != "c2" {
		t.Fatalf("agent chat over MCP: %+v", c)
	}
}

func TestDescribeActor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		c    store.Cause
		want string
	}{
		{store.Cause{Actor: store.ActorUser, Source: store.SourceUI}, "the user via the Syre UI"},
		{store.Cause{Actor: store.ActorAgent, ActorID: "c1"}, "agent c1"},
		{Scheduler, "the scheduler"},
		{Reaper, "Syre"},
		{store.Cause{}, "an unknown actor"},
	} {
		if got := DescribeActor(tc.c); got != tc.want {
			t.Errorf("DescribeActor(%+v) = %q, want %q", tc.c, got, tc.want)
		}
	}
}
