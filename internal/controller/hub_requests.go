package controller

import (
	"context"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// requestAs sends msgType to a worker and decodes its answer as T.
func requestAs[T any](ctx context.Context, h *Hub, workerID, msgType string, payload any, timeout time.Duration) (T, error) {
	var zero T
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, workerID, msgType, payload)
	if err != nil {
		return zero, err
	}
	return protocol.DecodePayload[T](env)
}

// workerSID is the sid of worker id ("" when it has no record).
func (h *Hub) workerSID(ctx context.Context, id string) string {
	if w, err := h.store.GetWorker(ctx, id); err == nil {
		return w.SID
	}
	return ""
}
