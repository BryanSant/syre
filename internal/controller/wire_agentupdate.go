package controller

import (
	"context"
	"net/http"

	"github.com/BryanSant/syre/internal/agentupdate"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// agentUpdatePart is the Hub's agent CLI updates and installs (internal/agentupdate).
type agentUpdatePart struct {
	agentUpdates *agentupdate.Service
}

// init builds the agent update service, routes its machine messages to it and registers
// its link hooks: a new connection is a new syred state, so its install attempts start
// over and the agents the fleet wants are installed.
func (p *agentUpdatePart) init(h *Hub) {
	p.agentUpdates = agentupdate.New(agentupdate.Deps{
		Store:           h.store,
		Links:           hubLinks{h.dispatch},
		Browsers:        agentUpdateBrowsers{h},
		Audit:           agentUpdateAudit{h},
		Logger:          h.logger,
		OnAgentsChanged: h.onWorkerAgentsChanged,
		OnPinsChanged:   h.afterPolicyChanged,
	})
	p.agentUpdates.Register(h.dispatch)
	h.dispatch.watchAs(partAgentUpdate, "", fleet.Watcher{
		Linked: h.onLinked(func(ctx context.Context, wc *workerConn) {
			h.agentUpdates.ForgetInstalls(wc.id)
			h.agentUpdates.ReconcileMachine(ctx, fleet.Machine{ID: wc.id, Name: wc.name}, wc.agents)
		}),
		Disconnected: func(_ context.Context, machine string) { h.agentUpdates.ForgetInstalls(machine) },
	})
}

// agentUpdateBrowsers is the browsers' live connections as agentupdate.Browsers.
type agentUpdateBrowsers struct{ h *Hub }

// BroadcastJSON sends every browser a message of msgType.
func (b agentUpdateBrowsers) BroadcastJSON(msgType string, payload any) {
	b.h.broadcastJSON(msgType, payload)
}

// agentUpdateAudit is the hub's audit log as agentupdate.Audit.
type agentUpdateAudit struct{ h *Hub }

// Record appends e (its actor from ctx when it names none).
func (a agentUpdateAudit) Record(ctx context.Context, e store.AuditEvent) { a.h.recordAudit(ctx, e) }

// onWorkerAgentsChanged follows a linked machine's new agents (agentupdate's
// OnAgentsChanged): the fleet sees them, and a sign-in of a new one is detected as at
// connect.
func (h *Hub) onWorkerAgentsChanged(ctx context.Context, from fleet.Link, w store.Worker, added []string) {
	view := toWorkerView(w, h.slotUse(ctx)[w.ID], h.WorkerMetrics(w.ID))
	h.broadcastFleetUpdate(protocol.FleetKindWorker, view)
	if len(added) == 0 {
		return
	}
	h.subscriptions.EnsureMockSubscriptions(ctx, added)
	if wc := h.dispatch.conn(from); wc != nil {
		h.subscriptions.Detect(fleet.Machine{ID: wc.id, Name: wc.name}, added)
	}
	h.subscriptions.AssignKeepersSoon()
}

// REST API routes for fleet coding-agent CLI updates.
func (s *Server) registerAgentUpdateRoutes() {
	s.mux.Handle("GET /api/agent-updates", s.requireBrowserAuth(s.handleGetAgentUpdates))
	s.mux.Handle("PUT /api/agent-updates/settings", s.requireBrowserAuth(s.handlePutAgentUpdateSettings))
	s.mux.Handle("POST /api/workers/{id}/agents/{agent}/install", s.requireBrowserAuth(s.byRef(ids.Machine, s.handleInstallAgent)))
}

func (s *Server) handleGetAgentUpdates(w http.ResponseWriter, r *http.Request) {
	hubapi.WriteJSON(w, http.StatusOK, s.hub.agentUpdates.Status(r.Context()))
}

func (s *Server) handlePutAgentUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var body agentupdate.AgentUpdateSettings
	if !hubapi.DecodeJSON(w, r, &body) {
		return
	}
	if err := s.hub.agentUpdates.SetSettings(r.Context(), body); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Every machine learns the pins now in force there (its sessions' self-updaters).
	if workers, err := s.store.ListWorkers(r.Context()); err == nil {
		for _, wk := range workers {
			s.hub.directives.PushMachine(r.Context(), wk.ID)
		}
	}
	s.hub.agentUpdates.PinsChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, s.hub.agentUpdates.Status(r.Context()))
}

func (s *Server) handleInstallAgent(w http.ResponseWriter, r *http.Request) {
	agent, ok := protocol.ParseAgentCLI(r.PathValue("agent"))
	if !ok {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "Syre does not install " + r.PathValue("agent")})
		return
	}
	if err := s.hub.agentUpdates.InstallAgent(r.Context(), r.PathValue("id"), agent); err != nil {
		writeControlError(w, err)
		return
	}
	hubapi.WriteJSON(w, http.StatusAccepted, map[string]string{"state": string(protocol.AgentInstallInstalling)})
}
