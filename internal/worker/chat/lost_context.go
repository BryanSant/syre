package chat

import (
	"context"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// lostHistoryTimeout bounds one fetch of the chat's history from the hub. A fetch that
// fails does not hold the turn: the prompt goes without it and the next one asks again.
const lostHistoryTimeout = 15 * time.Second

// lostContext tracks an agent session that is new although its chat is not: the chat's
// own agent session could not be resumed, so the engine started another, which has none
// of the conversation. The first prompt sent to that session carries the chat's raw-tail
// replay from the hub (protocol.AgentChatOpen.EngineHistory; docs/design/snapshots.md,
// "Raw-tail replay"). Every engine uses it the same way:
//
//   - mark when it starts a new agent session in place of one it could not resume;
//   - history before it sends a prompt (never a steer into a running turn), after any
//     restart: the text to put before the prompt (withHistory), and a token;
//   - settle with that token once the agent accepted the prompt.
//
// The loss stays marked until a prompt that carried the hub's answer was accepted: a
// failed fetch, or a prompt the agent refused, leaves it for the next prompt. Its lock is
// its own and held across no call, so an engine may use it with or without its own held.
type lostContext struct {
	mu sync.Mutex
	// loss numbers the session losses (0: none yet); settled is the last one a prompt
	// made good.
	loss, settled int
}

// mark records that the agent session is a new one with none of the chat.
func (l *lostContext) mark() {
	l.mu.Lock()
	l.loss++
	l.mu.Unlock()
}

// history is the chat's replay for the prompt of turn turnID when the agent session has
// none of the chat: its text ("" when there is nothing to replay, or nothing is lost) and
// the token to settle with once the agent accepted the prompt (0: nothing to settle). A
// fetch that fails says so in the chat (label names the agent) and settles nothing.
func (l *lostContext) history(ctx context.Context, fetch protocol.ChatHistoryFunc, turnID, label string, emit Emit) (text string, token int) {
	l.mu.Lock()
	loss, lost := l.loss, l.loss != l.settled
	l.mu.Unlock()
	if !lost || fetch == nil {
		return "", 0
	}
	hctx, cancel := context.WithTimeout(ctx, lostHistoryTimeout)
	defer cancel()
	text, err := fetch(hctx, turnID)
	if err != nil {
		emit(protocol.AgentChatEvent{Kind: protocol.EventStatus, TurnID: turnID, Status: protocol.ChatStatusWorking,
			Text: "Could not fetch this chat's history for the new " + label + " session (" + err.Error() + "); this message goes without it."})
		return "", 0
	}
	return text, loss
}

// settle records that the agent accepted the prompt history gave token for: its session
// has the conversation, unless it was lost again since.
func (l *lostContext) settle(token int) {
	if token == 0 {
		return
	}
	l.mu.Lock()
	if l.settled < token {
		l.settled = token
	}
	l.mu.Unlock()
}

// withHistory puts a replay before a prompt's text.
func withHistory(history, text string) string {
	if history == "" {
		return text
	}
	return history + "\n\n" + text
}
