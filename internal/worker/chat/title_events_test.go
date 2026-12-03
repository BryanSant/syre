package chat

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/BryanSant/syre/internal/protocol"
)

func TestACPSessionInfoUpdateEmitsTitle(t *testing.T) {
	var got []protocol.AgentChatEvent
	s := &acpSession{
		opts:      protocol.AgentChatOpen{ChatID: "c-acp"},
		sessionID: "s-1",
		emit:      func(ev protocol.AgentChatEvent) { got = append(got, ev) },
	}
	title := "  Refactor ACP framing  "
	// Emits even when idle between turns (t == nil).
	s.onUpdate("s-1", &acpUpdate{SessionUpdate: "session_info_update", Title: &title})
	if len(got) != 1 || got[0].Kind != protocol.EventTitle || got[0].Text != "Refactor ACP framing" || got[0].TurnID != "" {
		t.Fatalf("idle session_info_update: got %+v", got)
	}

	// Emits with active turn ID mid-turn.
	s.turn = &acpTurn{id: "turn-9"}
	next := "Fix ACP reconnect"
	s.onUpdate("s-1", &acpUpdate{SessionUpdate: "session_info_update", Title: &next})
	if len(got) != 2 || got[1].Kind != protocol.EventTitle || got[1].Text != "Fix ACP reconnect" || got[1].TurnID != "turn-9" {
		t.Fatalf("mid-turn session_info_update: got %+v", got)
	}

	// Skipped while replaying history (session/load).
	s.loading = true
	replay := "Stale replay title"
	s.onUpdate("s-1", &acpUpdate{SessionUpdate: "session_info_update", Title: &replay})
	if len(got) != 2 {
		t.Fatalf("loading session_info_update should be skipped, got %+v", got)
	}
}

func TestCodexThreadNameUpdatedEmitsTitle(t *testing.T) {
	var got []protocol.AgentChatEvent
	s := &codexSession{
		opts:     protocol.AgentChatOpen{ChatID: "c-codex"},
		threadID: "thr-1",
		procGen:  1,
		emit:     func(ev protocol.AgentChatEvent) { got = append(got, ev) },
	}
	// Between turns (s.turn == nil): emits title for matching thread.
	s.onNotify(1, "thread/name/updated", jsontext.Value(`{"threadId":"thr-1","threadName":"Debug codex rollout"}`))
	if len(got) != 1 || got[0].Kind != protocol.EventTitle || got[0].Text != "Debug codex rollout" {
		t.Fatalf("codex thread/name/updated: got %+v", got)
	}

	// Different thread is ignored.
	s.onNotify(1, "thread/name/updated", jsontext.Value(`{"threadId":"thr-other","threadName":"Wrong thread"}`))
	if len(got) != 1 {
		t.Fatalf("other thread name should be ignored: got %+v", got)
	}
}

func TestClaudeTitleRecordsEmitEventTitle(t *testing.T) {
	var got []protocol.AgentChatEvent
	s := &claudeSession{
		opts: protocol.AgentChatOpen{ChatID: "c-claude"},
		emit: func(ev protocol.AgentChatEvent) { got = append(got, ev) },
	}
	s.handle(&claudeLine{Type: "ai-title", AITitle: "Investigate OOM crash"})
	s.handle(&claudeLine{Type: "custom-title", CustomTitle: "OOM investigation"})
	if len(got) != 2 || got[0].Kind != protocol.EventTitle || got[0].Text != "Investigate OOM crash" ||
		got[1].Kind != protocol.EventTitle || got[1].Text != "OOM investigation" {
		t.Fatalf("claude title records: got %+v", got)
	}
}
