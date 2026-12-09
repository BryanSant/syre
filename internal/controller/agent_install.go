package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// MsgAgentInstallStatus (hub -> browsers) relays a machine's progress installing an
// agent's CLI (the Add Agent wizard).
const MsgAgentInstallStatus = "agent_install.status"

// AuditAgentInstall records that the user asked a machine to install an agent's CLI.
const AuditAgentInstall = "worker.agent_install"

// AgentInstallStatus is a machine's install progress, as browsers get it.
type AgentInstallStatus struct {
	WorkerID string `json:"worker_id"`
	protocol.WorkerAgentInstallStatus
}

// InstallAgent asks a connected machine to install agent's CLI. Its progress reaches
// browsers as agent_install.status; once installed, the machine reports its agents again
// and its sign-in is detected like any other.
func (h *Hub) InstallAgent(ctx context.Context, workerID string, agent protocol.AgentCLI) error {
	if !agent.Valid() {
		return fmt.Errorf("syre does not install %q", agent)
	}
	w, err := h.store.GetWorker(ctx, workerID)
	if err != nil {
		return err
	}
	wc := h.workerConnFor(w.ID)
	if wc == nil {
		return errors.New(w.Name + " is not connected")
	}
	if !h.sendWorkerJSON(wc, protocol.MsgWorkerAgentInstall, protocol.WorkerAgentInstall{Agent: agent}) {
		return errors.New(w.Name + " did not take the request; try again")
	}
	h.recordAudit(ctx, store.AuditEvent{
		Action: AuditAgentInstall, WorkerID: w.ID,
		Message:  fmt.Sprintf("Install %s on %s", agent, w.Name),
		MetaJSON: auditMeta(map[string]any{"agent": string(agent)}),
	})
	return nil
}

func (s *Server) handleInstallAgent(w http.ResponseWriter, r *http.Request) {
	agent, ok := protocol.ParseAgentCLI(r.PathValue("agent"))
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Syre does not install " + r.PathValue("agent")})
		return
	}
	if err := s.hub.InstallAgent(r.Context(), r.PathValue("id"), agent); err != nil {
		writeControlError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"state": string(protocol.AgentInstallInstalling)})
}

// onWorkerAgentInstallStatus relays a machine's install progress to browsers.
func (h *Hub) onWorkerAgentInstallStatus(wc *workerConn, env protocol.Envelope) {
	st, err := protocol.DecodePayload[protocol.WorkerAgentInstallStatus](env)
	if err != nil {
		return
	}
	if st.State.Done() {
		h.logger.Info("agent CLI install", "worker_id", wc.id, "agent", st.Agent, "state", st.State, "version", st.Version, "err", st.Error)
	}
	h.broadcastJSON(MsgAgentInstallStatus, AgentInstallStatus{WorkerID: wc.id, WorkerAgentInstallStatus: st})
}

// onWorkerAgents takes a connected machine's new agents (one was installed): the fleet
// sees them, and a sign-in of a new one is detected as at connect.
func (h *Hub) onWorkerAgents(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	p, err := protocol.DecodePayload[protocol.WorkerAgents](env)
	if err != nil {
		return
	}
	w, err := h.store.GetWorker(ctx, wc.id)
	if err != nil {
		return
	}
	var added []string
	for _, a := range p.Agents {
		if !slices.Contains(w.Agents, a) {
			added = append(added, a)
		}
	}
	if err := h.store.SetWorkerAgents(ctx, wc.id, p.Agents); err != nil {
		h.logger.Warn("store worker agents failed", "worker_id", wc.id, "err", err)
		return
	}
	w.Agents = p.Agents
	view := toWorkerView(w, h.slotUse(ctx)[wc.id], h.WorkerMetrics(wc.id))
	h.broadcastFleetUpdate(protocol.FleetKindWorker, view)
	if len(added) > 0 {
		h.ensureMockSubscriptions(ctx, added)
		h.detectSubscriptions(wc, added)
		h.assignKeepersSoon()
	}
}
