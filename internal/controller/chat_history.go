package controller

import (
	"context"
	"fmt"

	"github.com/BryanSant/syre/internal/hubchat"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/snapshot"
)

// onAgentChatHistoryRequest answers agent.chat.history.request: the chat's raw-tail
// replay (docs/design/snapshots.md, "Raw-tail replay") for the first prompt of an agent
// session syred had to start anew, because the chat's own could not be resumed. syred
// asks while it sends that prompt, so the replay goes with it whatever the hub knows of
// the lost session by then. A machine may only ask for a chat assigned to it.
func (h *Hub) onAgentChatHistoryRequest(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	req, err := protocol.DecodePayload[protocol.AgentChatHistoryRequest](env)
	if err != nil || req.RequestID == "" {
		return
	}
	res := h.chatHistoryFor(ctx, wc.id, req)
	res.RequestID, res.ChatID = req.RequestID, req.ChatID
	h.sendWorkerJSON(wc, protocol.MsgAgentChatHistoryResult, res)
}

// chatHistoryFor builds the replay machine asked for, and records it in the chat.
func (h *Hub) chatHistoryFor(ctx context.Context, machine string, req protocol.AgentChatHistoryRequest) protocol.AgentChatHistoryResult {
	cs, err := h.store.GetChatSession(ctx, req.ChatID)
	if err != nil || cs.WorkerID != machine {
		// The same answer for a chat that is not there and one that is another machine's.
		return protocol.AgentChatHistoryResult{Error: "no chat " + req.ChatID + " on this machine"}
	}
	if h.mods.snapshots == nil {
		return protocol.AgentChatHistoryResult{Error: "this hub keeps no chat histories"}
	}
	hist, carried, err := h.mods.snapshots.HistoryBefore(ctx, snapshot.ChatInfo{ID: cs.ID, SID: cs.SID}, req.TurnID)
	if err != nil {
		h.logger.Warn("read a chat's history for its new agent session failed", "chat", cs.SID, "err", err)
		return protocol.AgentChatHistoryResult{Error: err.Error()}
	}
	if carried || len(hist.Turns) == 0 {
		// The turn's prompt already carries a history (a fork's, a machine switch's), or
		// the chat has no earlier conversation.
		return protocol.AgentChatHistoryResult{}
	}
	intro := fmt.Sprintf("The %s session of this chat could not be resumed, so this is a new session with none of its conversation. ", cs.Agent)
	note := fmt.Sprintf("New %s session, %d %s replayed", cs.Agent, len(hist.Turns), "turn"+plural(len(hist.Turns)))
	if hist.Omitted > 0 {
		note += fmt.Sprintf(" (%d older left out)", hist.Omitted)
	}
	h.emitChatEvent(ctx, cs.ID, protocol.AgentChatEvent{Kind: protocol.EventNotice, TurnID: req.TurnID, Text: note + "."}, hubchat.EmitOpts{})
	return protocol.AgentChatHistoryResult{Text: hist.Preamble(intro), Turns: len(hist.Turns), Omitted: hist.Omitted}
}
