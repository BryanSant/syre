package controller

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/nowline"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/shellint"
)

// The ownership tree (docs/design/activity.md): an observed session's tree arrives apart
// from its status (MsgExternalSessionNodes) and is kept on its activity; a browser
// expanding a node asks its worker for the detail. The hub renders the tree syred sent:
// it never moves a node.

// nodeDetailTimeout bounds a node detail request to the worker.
const nodeDetailTimeout = 10 * time.Second

// onExternalSessionNodes puts an observed session's tree on its activity.
func (h *Hub) onExternalSessionNodes(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.ExternalSessionNodes](env)
	if err != nil || p.ExternalID == "" || h.store == nil {
		return
	}
	t, err := h.store.GetExternalTask(ctx, wc.id, p.ExternalID)
	if err != nil {
		return // not reported yet: its first status report comes with the next change
	}
	a, ok := h.sessionActivity("task:" + t.ID)
	if !ok {
		a = protocol.SessionActivity{TaskID: t.ID, State: protocol.ActivityDone, Coarse: true, Source: protocol.ActivitySourcePassive}
		if t.Status == protocol.TaskStatusRunning {
			a.State = protocol.ActivityWorking
		}
	}
	a.WorkerID = wc.id
	a.Nodes = p.Nodes
	a.At = time.Now().UTC()
	h.storeActivity(a, false)
}

// keepsDetail reports whether an activity from source says nothing about the session's
// processes, so the tree already known stays: the hub's own (from task status) and an
// observed session's status reports (its tree comes apart).
func keepsDetail(source protocol.ActivitySource) bool {
	switch source {
	case protocol.ActivitySourceHub, protocol.ActivitySourcePassive, protocol.ActivitySourceHook:
		return true
	case protocol.ActivitySourceStream, protocol.ActivitySourceLog:
	}
	return false
}

// summarizeNodes makes each node's lines ready for a browser: a command has its secrets
// redacted (shellint.Redact: TOKEN=… prefixes, --password, -p, Authorization headers,
// credentials in URLs, token-shaped values) before anything reads it, every line is
// capped, and a shell or server gets its readable line (procLine). The tree itself is
// syred's: no node moves.
func summarizeNodes(nodes []protocol.ActivityNode, dir string) []protocol.ActivityNode {
	out := make([]protocol.ActivityNode, len(nodes))
	for i, n := range nodes {
		if n.Command != "" {
			n.Command = textutil.Clip(shellint.Redact(n.Command), 300)
		}
		n.Title, n.Label = textutil.Clip(n.Title, 160), textutil.Clip(n.Label, 160)
		n.Summary = procLine(n, dir)
		out[i] = n
	}
	return out
}

// procLine is a shell's or server's readable line: the agent's description of it, else
// nowline's summary when nowline recognises a shell's command or a server's package/LSP.
// It is "" when neither says more than the command, so the command alone is the line,
// and for every other kind of node.
func procLine(n protocol.ActivityNode, dir string) string {
	switch n.Kind {
	case protocol.NodeShell, protocol.NodeServer:
	case protocol.NodeSubagent, protocol.NodeAgent:
		return ""
	}
	if n.Title != "" && n.Title != n.Command {
		return n.Title
	}
	if n.Command == "" {
		return ""
	}
	if n.Kind == protocol.NodeServer {
		if s := nowline.ServerSummary(n.Command); s != "" && s != n.Command {
			return s
		}
		return ""
	}
	if s := nowline.CommandSummary(n.Command, nowline.Context{Dir: dir}); s != n.Command {
		return s
	}
	return ""
}

// shellNodes are the shells of a tree that still run: the ones that may outlive their
// session (Shells left running). A shell under a node that is not kept hangs under the
// session.
func shellNodes(nodes []protocol.ActivityNode) []protocol.ActivityNode {
	var out []protocol.ActivityNode
	for _, n := range nodes {
		if n.Kind == protocol.NodeShell && !n.Finished() {
			n.ParentID = ""
			out = append(out, n)
		}
	}
	return out
}

// NodeDetail asks the worker running task's observed session for one node's detail.
func (h *Hub) NodeDetail(ctx context.Context, taskID, nodeID string) (protocol.NodeDetail, error) {
	t, err := h.store.GetTask(ctx, taskID)
	if err != nil {
		return protocol.NodeDetail{}, err
	}
	if t.ExternalID == "" || t.Origin != protocol.TaskOriginExternal {
		return protocol.NodeDetail{NodeID: nodeID, Reason: "Syre shows this detail for sessions started outside it; this one's is in its terminal."}, nil
	}
	if !h.IsWorkerConnected(t.WorkerID) {
		return protocol.NodeDetail{NodeID: nodeID, Reason: h.workerLabel(ctx, t.WorkerID) + " isn't connected, so the detail can't be read now."}, nil
	}
	rctx, cancel := context.WithTimeout(ctx, nodeDetailTimeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, t.WorkerID, protocol.MsgNodeDetail, protocol.NodeDetailRequest{ExternalID: t.ExternalID, NodeID: nodeID})
	if err != nil {
		return protocol.NodeDetail{NodeID: nodeID, Reason: "The machine didn't answer: " + err.Error()}, nil
	}
	return protocol.DecodePayload[protocol.NodeDetail](env)
}

// ChatNodeDetail asks the worker running chatID for one node's detail.
func (h *Hub) ChatNodeDetail(ctx context.Context, chatID, nodeID string) (protocol.NodeDetail, error) {
	cs, err := h.store.GetChatSession(ctx, chatID)
	if err != nil {
		return protocol.NodeDetail{}, err
	}
	if cs.WorkerID == "" || !h.IsWorkerConnected(cs.WorkerID) {
		return protocol.NodeDetail{NodeID: nodeID, Reason: h.workerLabel(ctx, cs.WorkerID) + " isn't connected, so the detail can't be read now."}, nil
	}
	rctx, cancel := context.WithTimeout(ctx, nodeDetailTimeout)
	defer cancel()
	env, err := h.RequestWorker(rctx, cs.WorkerID, protocol.MsgNodeDetail, protocol.NodeDetailRequest{ChatID: chatID, NodeID: nodeID})
	if err != nil {
		return protocol.NodeDetail{NodeID: nodeID, Reason: "The machine didn't answer: " + err.Error()}, nil
	}
	return protocol.DecodePayload[protocol.NodeDetail](env)
}

// handleNodeDetail serves GET /api/tasks/{id}/nodes/{node}: one node's detail.
func (s *Server) handleNodeDetail(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.NodeDetail(r.Context(), r.PathValue("id"), r.PathValue("node"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "task not found"})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusOK, res)
	}
}

// handleChatNodeDetail serves GET /api/chats/{id}/nodes/{node}: one node's detail for a
// Syre-owned agent chat.
func (s *Server) handleChatNodeDetail(w http.ResponseWriter, r *http.Request) {
	res, err := s.hub.ChatNodeDetail(r.Context(), r.PathValue("id"), r.PathValue("node"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "chat not found"})
	case err != nil:
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		hubapi.WriteJSON(w, http.StatusOK, res)
	}
}
