package controller

import (
	"context"

	"github.com/BryanSant/syre/internal/protocol"
)

// onAgentUsageObserved passes usage a chat or run saw on one machine to the machine
// keeping that subscription (subscription_keepers.go), which takes it as a rider: its own poll
// moves out and the subscription's numbers stay current.
func (h *Hub) onAgentUsageObserved(_ context.Context, wc *workerConn, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.AgentUsageShared](env)
	if err != nil || p.AccountID == "" || len(p.Usage) == 0 {
		return
	}
	keeper := h.keepers.keeperOf(p.AccountID)
	if keeper == "" || keeper == wc.id {
		return
	}
	p.FromWorker = wc.id
	h.sendWorkerJSONTo(keeper, protocol.MsgAgentUsageShared, p)
}
