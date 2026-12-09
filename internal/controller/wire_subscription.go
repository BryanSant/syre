package controller

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/directive"
	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
	"github.com/BryanSant/syre/internal/subscription"
)

// The fleet's subscriptions, sign-ins, keepers, balances and agent profiles
// (internal/subscription), wired to the hub.

// subscriptionPart is the Hub state of subscriptions: the Service, the box that seals
// per-record secrets (the subscriptions', and the hub's other sealed settings), and the
// xAI test seams.
type subscriptionPart struct {
	subscriptions *subscription.Service
	secretBox     *secrets.Box
	// xaiBase and xaiHTTP override the xAI Management API's base URL and client (tests).
	xaiBase           string
	xaiHTTP           *http.Client
	credRefresherOnce sync.Once
}

// init builds the subscription Service, clears the subscriptions' active slots (slots
// left marked active by a hub that stopped would keep subscriptions busy), and registers
// the sign-in and harvest messages and the link hooks.
func (p *subscriptionPart) init(h *Hub) {
	p.subscriptions = subscription.New(subscription.Deps{
		Store:               h.store,
		Box:                 func() *secrets.Box { return p.secretBox },
		Links:               hubLinks{h.dispatch},
		Machines:            subscriptionMachines{h},
		Updates:             browserUpdates{h},
		Audit:               subscriptionAudit{h},
		Timeline:            hubTimeline{h},
		Background:          hubBackground{h},
		Policy:              subscriptionPolicy{h},
		Push:                subscriptionPush{h},
		OnAccountsChanged:   h.broadcastAccounts,
		OnSubscriptionAdded: func(ctx context.Context) { h.agentUpdates.ReconcileFleet(ctx) },
		XAIBase:             func() string { return p.xaiBase },
		XAIHTTP:             func() *http.Client { return p.xaiHTTP },
		Logger:              h.logger,
	})
	p.subscriptions.ResetActiveSlots(h.ctx)
	p.subscriptions.Register(h.dispatch)
	h.dispatch.watchAs(partSubscription, "", fleet.Watcher{
		Linked: h.onLinked(func(ctx context.Context, wc *workerConn) {
			p.subscriptions.Linked(ctx, fleet.Machine{ID: wc.id, Name: wc.name}, wc.agents)
		}),
		Disconnected: p.subscriptions.Disconnected,
	})
}

// SetSecretBox gives the hub the box that seals per-record secrets and starts the
// subscriptions' OAuth refresher loop.
func (h *Hub) SetSecretBox(b *secrets.Box) {
	h.secretBox = b
	h.startCredentialRefresher()
}

// startCredentialRefresher launches the hub's single-threaded OAuth token refresh
// and cooldown recovery loop once per hub lifetime.
func (h *Hub) startCredentialRefresher() {
	if h == nil || h.store == nil || h.secretBox == nil {
		return
	}
	h.credRefresherOnce.Do(func() {
		ref := auth.NewRefresher(auth.RefresherOptions{
			Store:  h.store,
			Box:    h.secretBox,
			Logger: h.logger,
			OnUpdated: func(ctx context.Context) {
				h.subscriptions.BroadcastChanged(ctx)
				h.kickScheduler()
			},
			OnSubscriptionRefreshed: func(ctx context.Context, subscriptionID string) {
				h.subscriptions.PushRefreshed(ctx, subscriptionID)
			},
			OnSubscriptionExpired: func(_ context.Context, subscriptionID, provider, name, reason string) {
				h.pushCredentialExpired(subscriptionID, provider, name, reason)
			},
			OnSubscriptionExpiring: func(_ context.Context, subscriptionID, provider, name string, expiresAt time.Time) {
				h.pushCredentialExpiring(subscriptionID, provider, name, expiresAt)
			},
		})
		h.goBackground(func(ctx context.Context) {
			ref.Run(ctx)
		})
	})
}

// registerSubscriptionRoutes registers the subscriptions' and the fleet accounts' routes.
func (s *Server) registerSubscriptionRoutes() {
	m := s.hub.subscriptions
	s.mux.Handle("GET /api/subscriptions", s.requireBrowserAuth(m.HandleList))
	s.mux.Handle("POST /api/subscriptions", s.requireBrowserAuth(m.HandleCreate))
	s.mux.Handle("POST /api/subscriptions/import-from-machine", s.requireBrowserAuth(m.HandleImportFromMachine))
	s.mux.Handle("GET /api/subscriptions/{id}", s.requireBrowserAuth(m.HandleGet))
	s.mux.Handle("PATCH /api/subscriptions/{id}", s.requireBrowserAuth(m.HandleUpdate))
	s.mux.Handle("DELETE /api/subscriptions/{id}", s.requireBrowserAuth(m.HandleDelete))
	s.mux.Handle("GET /api/agents/accounts", s.requireBrowserAuth(s.handleListAgentAccounts))
	s.mux.Handle("POST /api/agents/accounts/refresh", s.requireBrowserAuth(s.handleRefreshAgentAccounts))
	s.mux.Handle("PUT /api/agents/accounts/xai-management-key", s.requireBrowserAuth(m.HandlePutXAIManagementKey))
	s.mux.Handle("DELETE /api/agents/accounts/xai-management-key", s.requireBrowserAuth(m.HandleDeleteXAIManagementKey))
}

// registerAgentProfileRoutes registers the agent profiles' and setup bindings' routes.
func (s *Server) registerAgentProfileRoutes() {
	m := s.hub.subscriptions
	s.mux.Handle("GET /api/agent-profiles", s.requireBrowserAuth(m.HandleListProfiles))
	s.mux.Handle("POST /api/agent-profiles", s.requireBrowserAuth(m.HandleCreateProfile))
	s.mux.Handle("GET /api/agent-profiles/{id}", s.requireBrowserAuth(m.HandleGetProfile))
	s.mux.Handle("PATCH /api/agent-profiles/{id}", s.requireBrowserAuth(m.HandleUpdateProfile))
	s.mux.Handle("DELETE /api/agent-profiles/{id}", s.requireBrowserAuth(m.HandleDeleteProfile))
	s.mux.Handle("GET /api/agent-setup", s.requireBrowserAuth(m.HandleListSetupBindings))
	s.mux.Handle("PUT /api/agent-setup", s.requireBrowserAuth(m.HandleUpsertSetupBinding))
	s.mux.Handle("DELETE /api/agent-setup/{scope}/{id}", s.requireBrowserAuth(m.HandleDeleteSetupBinding))
}

// broadcastAccounts pushes the fleet's whole account list to browsers.
func (h *Hub) broadcastAccounts(ctx context.Context) {
	views, err := h.agentAccountViews(ctx)
	if err != nil {
		return
	}
	h.broadcastJSON(protocol.MsgFleetUpdate, protocol.FleetUpdatePayload{Kind: protocol.FleetKindAgentAccounts, Accounts: views})
}

// applyXAIBalance adds the stored balance (or why there is none) to a Grok account's
// view. An account with no management key is left as it is.
func (h *Hub) applyXAIBalance(ctx context.Context, v *AgentAccountView) {
	b := h.subscriptions.XAIBalance(ctx, v.Agent, v.ID)
	if !b.Configured {
		return
	}
	v.XAIManagementKey = true
	if b.Credits != nil {
		v.Credits = b.Credits
	}
	if b.Note != "" {
		v.BalanceNote = b.Note
	}
}

// loginPtyWorkerLocked returns the workerConn for a handover login PTY if taskID is a
// login PTY. allowed is true only when c is the requesting browser session that owns it.
// The caller holds h.mu (the subscriptions' lock is a leaf below it).
func (h *Hub) loginPtyWorkerLocked(c *browserClient, taskID string) (wc *workerConn, isLoginPty bool, allowed bool) {
	machine, isLoginPty, allowed := h.subscriptions.LoginPty(loginBrowser{h, c}, taskID)
	if !allowed {
		return nil, isLoginPty, false
	}
	return h.workers[machine], true, true
}

// loginBrowser is a browser connection as a sign-in's owner: equal for the same
// connection.
type loginBrowser struct {
	h *Hub
	c *browserClient
}

// Send sends the connection a message.
func (b loginBrowser) Send(msgType string, payload any) { b.h.sendBrowserJSON(b.c, msgType, payload) }

// subscriptionMachines is what the hub knows of its connected machines, as
// subscriptions ask for it.
type subscriptionMachines struct{ h *Hub }

// AnyLinked is some connected machine.
func (m subscriptionMachines) AnyLinked() string {
	m.h.mu.RLock()
	defer m.h.mu.RUnlock()
	for id := range m.h.workers {
		return id
	}
	return ""
}

// ChatAgents is the agents machine runs as agent chats.
func (m subscriptionMachines) ChatAgents(machine string) map[string]bool {
	m.h.mu.RLock()
	defer m.h.mu.RUnlock()
	if wc := m.h.workers[machine]; wc != nil {
		return wc.chatAgents
	}
	return nil
}

// OpenChats is each machine's open chats from its last heartbeat.
func (m subscriptionMachines) OpenChats() map[string][]string {
	open := map[string][]string{}
	m.h.mu.RLock()
	defer m.h.mu.RUnlock()
	for workerID, wm := range m.h.workerMetrics {
		if wm != nil && len(wm.OpenChats) > 0 {
			open[workerID] = slices.Clone(wm.OpenChats)
		}
	}
	return open
}

// HubMachine returns a test of whether a machine record is the hub's own machine.
func (m subscriptionMachines) HubMachine() func(store.Worker) bool {
	host := ""
	if m.h.hostname != nil {
		host = m.h.hostname()
	}
	return func(w store.Worker) bool { return isLocalhostWorker(w, host) }
}

// Resolve is the machine id ref names.
func (m subscriptionMachines) Resolve(ctx context.Context, ref string) string {
	return m.h.resolveMachine(ctx, ref)
}

// subscriptionAudit is the hub's audit log, taking the whole event.
type subscriptionAudit struct{ h *Hub }

// Record appends e, attributed to the actor in ctx.
func (a subscriptionAudit) Record(ctx context.Context, e store.AuditEvent) { a.h.recordAudit(ctx, e) }

// subscriptionPolicy is the orchestrator policy set_policy(agent.setup) honours.
type subscriptionPolicy struct{ h *Hub }

// WritesConfirm reports orchestrator_policy_writes=confirm.
func (p subscriptionPolicy) WritesConfirm(ctx context.Context) bool {
	return p.h.directives.PolicyWrites(ctx) == directive.PolicyWritesConfirm
}

// OrchestratorCause is the cause of a policy change the orchestrator makes.
func (p subscriptionPolicy) OrchestratorCause(ctx context.Context) store.Cause {
	return p.h.directives.OrchestratorCause(ctx)
}

// subscriptionPush notifies the people's devices about a subscription's sign-in.
type subscriptionPush struct{ h *Hub }

// CredentialExpired says the sign-in expired.
func (p subscriptionPush) CredentialExpired(subscriptionID, provider, name, reason string) {
	p.h.pushCredentialExpired(subscriptionID, provider, name, reason)
}
