package worker

import (
	"context"
	"errors"
	"sync"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// A chat's raw-tail replay from the hub (docs/design/snapshots.md, "Raw-tail replay"),
// for an engine whose agent session had to be started anew because the chat's own could
// not be resumed: the engine asks while it sends that session's first prompt
// (agent.chat.history.request), and the hub answers from the chat's events
// (agent.chat.history.result).

// chatHistoryRequests are the history requests the hub has not answered yet.
type chatHistoryRequests struct {
	mu      sync.Mutex
	waiting map[string]chan protocol.AgentChatHistoryResult
}

// attachChatHistory registers the hub's answers.
func (d *Daemon) attachChatHistory() {
	d.handlers.Handle(protocol.MsgAgentChatHistoryResult, func(_ context.Context, env protocol.Envelope) {
		res, err := protocol.DecodePayload[protocol.AgentChatHistoryResult](env)
		if err != nil {
			d.logger.Warn("decode agent.chat.history.result failed", "err", err)
			return
		}
		d.chatHistory.mu.Lock()
		ch := d.chatHistory.waiting[res.RequestID]
		delete(d.chatHistory.waiting, res.RequestID)
		d.chatHistory.mu.Unlock()
		if ch != nil {
			ch <- res // buffered: the one answer never blocks the read loop
		}
	})
}

// fetchChatHistory asks the hub for chat chatID's replay for the prompt of turn turnID
// and waits for it until ctx ends. "" when the chat has nothing to replay.
func (d *Daemon) fetchChatHistory(ctx context.Context, chatID, turnID string) (string, error) {
	d.sendMu.RLock()
	linked := d.queues != nil
	d.sendMu.RUnlock()
	if !linked {
		return "", errors.New("this machine is not linked to the hub")
	}
	id := ids.UUID()
	ch := make(chan protocol.AgentChatHistoryResult, 1)
	h := &d.chatHistory
	h.mu.Lock()
	if h.waiting == nil {
		h.waiting = map[string]chan protocol.AgentChatHistoryResult{}
	}
	h.waiting[id] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.waiting, id)
		h.mu.Unlock()
	}()
	d.sendJSON(protocol.MsgAgentChatHistoryRequest, protocol.AgentChatHistoryRequest{ChatID: chatID, RequestID: id, TurnID: turnID})
	select {
	case res := <-ch:
		if res.Error != "" {
			return "", errors.New(res.Error)
		}
		return res.Text, nil
	case <-ctx.Done():
		return "", errors.New("the hub did not answer in time")
	}
}
