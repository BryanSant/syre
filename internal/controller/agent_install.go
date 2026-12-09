package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"

	"github.com/BryanSant/syre/internal/audit"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// agentInstallState tracks which (worker, agent) pairs have already been requested for
// automatic fleet-wide provisioning during a worker's current connection so unsupported
// or failed installs are never retried in a loop.
type agentInstallState struct {
	mu        sync.Mutex
	attempted map[string]map[protocol.AgentCLI]bool
}

func (s *agentInstallState) markAttempted(workerID string, agent protocol.AgentCLI) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempted == nil {
		s.attempted = map[string]map[protocol.AgentCLI]bool{}
	}
	if s.attempted[workerID] == nil {
		s.attempted[workerID] = map[protocol.AgentCLI]bool{}
	}
	if s.attempted[workerID][agent] {
		return false
	}
	s.attempted[workerID][agent] = true
	return true
}

func (s *agentInstallState) forget(workerID string) {
	s.mu.Lock()
	delete(s.attempted, workerID)
	s.mu.Unlock()
}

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
		MetaJSON: audit.Meta(map[string]any{"agent": string(agent)}),
	})
	return nil
}

func (s *Server) handleInstallAgent(w http.ResponseWriter, r *http.Request) {
	agent, ok := protocol.ParseAgentCLI(r.PathValue("agent"))
	if !ok {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "Syre does not install " + r.PathValue("agent")})
		return
	}
	if err := s.hub.InstallAgent(r.Context(), r.PathValue("id"), agent); err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusAccepted, map[string]string{"state": string(protocol.AgentInstallInstalling)})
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

// desiredFleetAgents returns the sorted list of installable agent CLIs that have at least
// one non-disabled subscription in the fleet.
func (h *Hub) desiredFleetAgents(ctx context.Context) []protocol.AgentCLI {
	subs, err := h.store.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil {
		return nil
	}
	seen := map[protocol.AgentCLI]bool{}
	var out []protocol.AgentCLI
	for _, sub := range subs {
		if sub.Status == protocol.SubscriptionStatusDisabled {
			continue
		}
		agent, ok := protocol.ParseAgentCLI(sub.Provider)
		if !ok || seen[agent] {
			continue
		}
		seen[agent] = true
		out = append(out, agent)
	}
	slices.Sort(out)
	return out
}

// reconcileWorkerAgents ensures a connected machine has every agent CLI backed by an
// active fleet subscription, automatically queuing installs for missing CLIs at most once
// per connection.
func (h *Hub) reconcileWorkerAgents(ctx context.Context, wc *workerConn, installed []string) {
	if wc == nil {
		return
	}
	desired := h.desiredFleetAgents(ctx)
	for _, agent := range desired {
		if slices.Contains(installed, string(agent)) {
			continue
		}
		if !h.agentInstalls.markAttempted(wc.id, agent) {
			continue
		}
		if !h.sendWorkerJSON(wc, protocol.MsgWorkerAgentInstall, protocol.WorkerAgentInstall{Agent: agent}) {
			continue
		}
		h.logger.Info("auto-provisioning agent CLI on worker", "worker_id", wc.id, "machine", wc.name, "agent", agent)
		h.recordAudit(ctx, store.AuditEvent{
			Action:   AuditAgentInstall,
			WorkerID: wc.id,
			Message:  fmt.Sprintf("Auto-install %s on %s", agent, wc.name),
			MetaJSON: audit.Meta(map[string]any{"agent": string(agent), "auto": true}),
		})
	}
}

// reconcileFleetAgents queues missing subscribed agent CLIs across all connected workers.
func (h *Hub) reconcileFleetAgents(ctx context.Context) {
	h.mu.RLock()
	conns := make([]*workerConn, 0, len(h.workers))
	for _, wc := range h.workers {
		conns = append(conns, wc)
	}
	h.mu.RUnlock()
	for _, wc := range conns {
		w, err := h.store.GetWorker(ctx, wc.id)
		if err != nil {
			continue
		}
		h.reconcileWorkerAgents(ctx, wc, w.Agents)
	}
}
