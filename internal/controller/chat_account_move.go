package controller

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"math"
	"slices"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/subscription"
)

// moveChatOffUsedUpAccount runs when a chat's turn failed because its account's usage
// window is used up. The account's subscription cools down until the window resets, so
// everything new moves to the next one in the person's order at once. When that leaves
// the chat another account (routing.NextAccount, through retargetChat) and the turn
// failed before the agent did anything, the hub says so in the chat and sends the
// person's message again there: no click, and no work done twice. A turn that had
// already answered or run a tool is left as it failed, with its error card, because
// sending it again would repeat that work.
func (h *Hub) moveChatOffUsedUpAccount(ctx context.Context, chatID, turnID string, failed protocol.AgentChatError) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil || cs.AccountID == "" || cs.Status == protocol.ChatStatusSuspended {
		return
	}
	if cs.TaskID != "" {
		// A task's run has its own way on: the recovery policy runs it again on another
		// account or agent (store.RecoveryActionSwitchModelOrAgent).
		return
	}
	from := cs.AccountID
	h.subscriptions.MarkUsedUp(ctx, from, failed.Message, failed.ResetsAt)

	moved := cs
	if note, blocked := h.retargetChat(ctx, &moved); note == "" || blocked != "" || moved.AccountID == "" || moved.AccountID == from {
		return
	}
	prompt, ok := h.unansweredPrompt(ctx, chatID, turnID)
	if !ok {
		return
	}
	text := fmt.Sprintf("%s is used up. Syre moved this chat to %s and sent your message again.",
		h.accountName(ctx, from), h.accountName(ctx, moved.AccountID))
	h.emitChatEvent(ctx, chatID, protocol.AgentChatEvent{Kind: protocol.EventNotice, Text: text}, hubchat.EmitOpts{})
	// The send moves the chat itself (settleChatTarget), records the substitution and
	// tells the browsers.
	req := hubchat.SendRequest{SessionID: chatID, Content: prompt.Text, Attachments: prompt.Attachments}
	if err := h.sendAgentChat(ctx, cs, req); err != nil {
		h.logger.Warn("resend after a used-up account", "chat_id", chatID, "from", from, "to", moved.AccountID, "err", err)
	}
}

// agentDidSomething are the events that show the agent answered or acted in a turn.
var agentDidSomething = []protocol.ChatEventKind{
	protocol.EventMessage, protocol.EventMessageDelta, protocol.EventToolCall, protocol.EventSubagent, protocol.EventJob,
}

// unansweredPrompt is the person's message that started turn turnID, when the turn
// ended before the agent answered or ran a tool.
func (h *Hub) unansweredPrompt(ctx context.Context, chatID, turnID string) (protocol.AgentChatEvent, bool) {
	events, err := h.store.ListChatEventsBefore(ctx, chatID, math.MaxInt64, 500)
	if err != nil {
		return protocol.AgentChatEvent{}, false
	}
	var prompt protocol.AgentChatEvent
	found := false
	for _, e := range events {
		if e.TurnID != turnID {
			continue
		}
		if slices.Contains(agentDidSomething, e.Kind) {
			return protocol.AgentChatEvent{}, false
		}
		if e.Kind == protocol.EventUserMessage {
			if json.Unmarshal([]byte(e.JSON), &prompt, protocol.JSONOptions) != nil {
				return protocol.AgentChatEvent{}, false
			}
			found = true
		}
	}
	return prompt, found && prompt.Text != ""
}

// accountName is account id as a person knows it: its subscription's name.
func (h *Hub) accountName(ctx context.Context, id string) string {
	if p, err := h.store.GetSubscription(ctx, id); err == nil && p.Name != "" {
		return p.Name
	}
	if a := subscription.AgentName(id); a != "" {
		return a
	}
	return id
}
