package question

import (
	"context"
	"encoding/json/v2"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// TurnRole is who wrote one message in a question's earlier conversation turns.
type TurnRole string

const (
	TurnRoleUser      TurnRole = "user"
	TurnRoleAssistant TurnRole = "assistant"
)

// ContextTurn is one user or assistant message from earlier in the asking session,
// fetched on demand when the user asks to see previous turns in the Decisions dialog.
type ContextTurn struct {
	Role TurnRole  `json:"role"`
	Text string    `json:"text"`
	At   time.Time `json:"at,omitzero"`
}

// ContextTurns is the response of GET /api/questions/{id}/turns: the recent preceding
// user and assistant messages of the session that asked the question.
type ContextTurns struct {
	Available bool          `json:"available"`
	Turns     []ContextTurn `json:"turns,omitempty"`
	Truncated bool          `json:"truncated,omitzero"`
	Reason    string        `json:"reason,omitempty"`
}

// chatEventScanLimit is how many of a chat's newest stored events are read to rebuild
// its recent context: the turns before a question, its tool calls, the orchestrator's
// context pack. Newest, so a long chat yields what led up to the question, not its start.
const chatEventScanLimit = 5000

const (
	defaultEarlierTurnsLimit = 8
	maxEarlierTurnsLimit     = 20
	maxEarlierTurnRunes      = 12000
)

// EarlierTurns returns up to limit recent user and assistant messages preceding q's
// current closing message, for both managed chats and observed external sessions.
func (s *Service) EarlierTurns(ctx context.Context, id string, limit int) (ContextTurns, error) {
	q, err := s.store.GetQuestion(ctx, id)
	if err != nil {
		return ContextTurns{}, err
	}
	if limit <= 0 {
		limit = defaultEarlierTurnsLimit
	}
	if limit > maxEarlierTurnsLimit {
		limit = maxEarlierTurnsLimit
	}

	var events []protocol.AgentChatEvent
	switch {
	case q.ChatID != "":
		rows, err := s.store.ListChatEventsBefore(ctx, q.ChatID, 0, chatEventScanLimit)
		if err != nil {
			return ContextTurns{}, err
		}
		events = make([]protocol.AgentChatEvent, 0, len(rows))
		for _, r := range rows {
			if r.Kind != protocol.EventUserMessage && r.Kind != protocol.EventMessage {
				continue
			}
			var ev protocol.AgentChatEvent
			if json.Unmarshal([]byte(r.JSON), &ev, protocol.JSONOptions) != nil {
				continue
			}
			events = append(events, ev)
		}
	case q.TaskID != "":
		if s.observed == nil {
			return ContextTurns{Available: false, Reason: "observed session transcripts are not available"}, nil
		}
		tr, terr := s.observed.Transcript(ctx, q.TaskID)
		if terr != nil {
			return ContextTurns{Available: false, Reason: terr.Error()}, nil //nolint:nilerr // transcript unavailability is returned as a structured Reason
		}
		if !tr.Available {
			reason := strings.TrimSpace(tr.Reason)
			if reason == "" {
				reason = "the session's transcript is not available"
			}
			return ContextTurns{Available: false, Reason: reason}, nil
		}
		events = tr.Events
	default:
		return ContextTurns{Available: false, Reason: "this question has no session transcript"}, nil
	}

	turns := extractContextTurns(events, q)
	truncated := false
	if len(turns) > limit {
		turns = turns[len(turns)-limit:]
		truncated = true
	}
	return ContextTurns{Available: true, Turns: turns, Truncated: truncated}, nil
}

// extractContextTurns turns a session's event stream into top-level user and assistant
// messages, dropping the final assistant message when it is already shown on q.
func extractContextTurns(events []protocol.AgentChatEvent, q store.Question) []ContextTurn {
	var out []ContextTurn
	for _, ev := range events {
		if ev.ParentToolCallID != "" {
			continue
		}
		text := strings.TrimSpace(ev.Text)
		if text == "" {
			continue
		}
		switch ev.Kind {
		case protocol.EventUserMessage:
			if strings.HasPrefix(text, hubchat.NotePrefix) {
				continue
			}
			out = append(out, ContextTurn{Role: TurnRoleUser, Text: clipTurnText(text), At: ev.At})
		case protocol.EventMessage:
			out = append(out, ContextTurn{Role: TurnRoleAssistant, Text: clipTurnText(text), At: ev.At})
		case protocol.EventSessionReady, protocol.EventStatus, protocol.EventMessageDelta,
			protocol.EventThoughtDelta, protocol.EventToolCall, protocol.EventPlan,
			protocol.EventElicitation, protocol.EventElicitationOK, protocol.EventUsage,
			protocol.EventRateLimit, protocol.EventTurnEnd, protocol.EventSubagent,
			protocol.EventJob, protocol.EventError, protocol.EventTitle, protocol.EventNotice,
			protocol.EventSteerHeard, protocol.EventSyreNote, protocol.EventMachineSwitched,
			protocol.EventContinued:
		}
	}
	// Drop the trailing assistant message when it is already shown in the question card.
	if len(out) > 0 && out[len(out)-1].Role == TurnRoleAssistant && turnAlreadyShown(out[len(out)-1].Text, q) {
		out = out[:len(out)-1]
	}
	return out
}

func turnAlreadyShown(text string, q store.Question) bool {
	shown := strings.TrimSpace(q.Context)
	if shown == "" {
		shown = strings.TrimSpace(q.Prompt)
	}
	if shown == "" {
		return false
	}
	shown = strings.TrimPrefix(shown, "…\n")
	shown = strings.TrimPrefix(shown, "…")
	shown = strings.TrimSpace(shown)
	if shown == "" {
		return false
	}
	t := strings.TrimSpace(text)
	return t == shown || strings.HasSuffix(t, shown) || strings.HasSuffix(shown, t)
}

func clipTurnText(s string) string {
	r := []rune(s)
	if len(r) <= maxEarlierTurnRunes {
		return s
	}
	tail := string(r[len(r)-maxEarlierTurnRunes:])
	if nl := strings.IndexByte(tail, '\n'); nl >= 0 && nl < len(tail)-1 {
		tail = tail[nl+1:]
	}
	return "…\n" + strings.TrimSpace(tail)
}
