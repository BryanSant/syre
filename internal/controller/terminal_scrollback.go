package controller

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// Terminal scrollback ranges (SYR-HXACJ). A browser keeps only a window of a terminal
// in memory and reads older lines, or searches the whole history, from the worker that
// ran the task: the hub relays GET /api/tasks/{id}/scrollback as a pty.scrollback
// request and returns the worker's answer. Nothing of it is stored on the hub.

const scrollbackFetchTimeout = 10 * time.Second

// TerminalScrollback asks the worker that ran taskID for a range of its scrollback.
func (h *Hub) TerminalScrollback(ctx context.Context, taskID string, req protocol.PtyScrollbackRequest) (protocol.PtyScrollbackResult, error) {
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.PtyScrollbackResult{}, err
	}
	workerID := t.WorkerID
	h.mu.RLock()
	if wid, ok := h.taskWorker[t.ID]; ok {
		workerID = wid
	}
	h.mu.RUnlock()
	if workerID == "" || !h.IsWorkerConnected(workerID) {
		return protocol.PtyScrollbackResult{}, offlineFailure(ctx, h, workerID)
	}
	req.TaskID = t.ID
	rctx, cancel := context.WithTimeout(ctx, scrollbackFetchTimeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, workerID, protocol.MsgPtyScrollback, req)
	if err != nil {
		return protocol.PtyScrollbackResult{}, err
	}
	return protocol.DecodePayload[protocol.PtyScrollbackResult](env)
}

// handleTerminalScrollback serves GET /api/tasks/{id}/scrollback?line=&count=&end_line=&q=.
func (s *Server) handleTerminalScrollback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	num := func(k string) int64 {
		n, _ := strconv.ParseInt(strings.TrimSpace(q.Get(k)), 10, 64)
		return max(n, 0)
	}
	req := protocol.PtyScrollbackRequest{
		Line:    num("line"),
		Count:   int(min(num("count"), protocol.ScrollbackMaxLines)),
		EndLine: num("end_line"),
		Query:   q.Get("q"),
	}
	res, err := s.hub.TerminalScrollback(r.Context(), r.PathValue("id"), req)
	var failure *inspectFailure
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
	case errors.As(err, &failure):
		writeJSON(w, failure.Status, map[string]string{"error": failure.Msg})
	case err != nil:
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
	case res.Error != "":
		writeJSON(w, http.StatusNotFound, res)
	default:
		writeJSON(w, http.StatusOK, res)
	}
}
