package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BryanSant/syre/internal/fleet"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
)

// subscriptionPart is the Hub state of subscriptions (subscriptions.go and the files
// beside it): sign-ins, credential harvests, leases, keepers, balances and spend. The
// maps are guarded by the hub's mu.
type subscriptionPart struct {
	// spend caches API-key accounts' cost (account_spend.go).
	spend spendCache
	// keepers is which machine keeps (probes) each subscription (subscription_keepers.go).
	keepers subscriptionKeepers
	// xai holds Grok accounts' prepaid balances and secretBox seals their management keys
	// (xai_balance.go); xaiBase and xaiHTTP are test seams.
	xai       xaiBalances
	secretBox *secrets.Box
	xaiBase   string
	xaiHTTP   *http.Client

	loginSessions  map[string]*loginSession // active agent login sessions (loginID -> owner)
	loginPtys      map[string]*loginSession // handover login PTYs (ptyID -> owner)
	harvestWaiters map[string]chan protocol.CredentialHarvestResult
	// autoHarvests are the sign-in detections asked of machines (subscription_detect.go).
	autoHarvests       map[string]autoHarvest
	subscriptionLeases map[string]string // ownerKey ("task:<id>" or "chat:<id>") -> subscription ID
	credRefresherOnce  sync.Once
}

// init clears the subscriptions' active slots (slots left marked active by a hub that
// stopped would keep subscriptions busy) and registers the sign-in and harvest messages
// and the link hooks.
func (*subscriptionPart) init(h *Hub) {
	if h.store != nil {
		if err := h.store.ResetAllSubscriptionActiveSlots(h.ctx); err != nil {
			h.logger.Warn("could not reset the subscriptions' active slots", "err", err)
		}
	}
	h.dispatch.Handle(protocol.MsgAgentLoginEvent, h.onConn(func(_ context.Context, wc *workerConn, env protocol.Envelope) {
		h.onAgentLoginEvent(wc, env)
	}))
	h.dispatch.Handle(protocol.MsgCredentialHarvestResult, h.onConn(h.onCredentialHarvestResult))
	h.dispatch.watchAs(partSubscription, "", fleet.Watcher{
		Linked:       h.onLinked(h.subscriptionsLinked),
		Disconnected: h.subscriptionsDisconnected,
	})
}

// subscriptionsLinked starts over the subscriptions a (re)connected machine keeps (a new
// connection is a new syred state), creates the mock subscriptions and detects its
// sign-ins.
func (h *Hub) subscriptionsLinked(ctx context.Context, wc *workerConn) {
	h.keepers.forget(wc.id)
	h.ensureMockSubscriptions(ctx, wc.agents)
	h.detectSubscriptions(wc, wc.agents)
	h.assignKeepersSoon()
}

// subscriptionsDisconnected ends a machine's sign-ins; what it kept moves to another
// machine with the CLI.
func (h *Hub) subscriptionsDisconnected(_ context.Context, machine string) {
	h.cleanupWorkerLogins(machine)
	h.keepers.forget(machine)
	h.assignKeepersSoon()
}

// knownSubscriptionProviders maps each agent CLI a person can add a subscription for to its
// primary API-key env var. (The mock engine's subscriptions are seeded by the hub.)
var knownSubscriptionProviders = map[string]string{
	"claude":   "ANTHROPIC_API_KEY",
	"codex":    "OPENAI_API_KEY",
	"copilot":  "COPILOT_GITHUB_TOKEN",
	"grok":     "XAI_API_KEY",
	"agy":      "GEMINI_API_KEY",
	"muse":     "META_API_KEY",
	"opencode": "OPENROUTER_API_KEY",
	"kiro":     "KIRO_API_KEY",
	"pi":       "OPENAI_API_KEY",
}

func isValidSubscriptionProvider(p string) bool {
	_, ok := knownSubscriptionProviders[p]
	return ok
}

func isValidSubscriptionAuthType(t protocol.SubscriptionAuthType) bool {
	switch t {
	case protocol.SubscriptionAuthOAuthBundle, protocol.SubscriptionAuthDeviceFlow, protocol.SubscriptionAuthAPIKey:
		return true
	default:
		return false
	}
}

func isValidSubscriptionStatus(st protocol.SubscriptionStatus) bool {
	switch st {
	case protocol.SubscriptionStatusActive, protocol.SubscriptionStatusCoolingDown, protocol.SubscriptionStatusExpired, protocol.SubscriptionStatusDisabled:
		return true
	default:
		return false
	}
}

func subscriptionToMeta(p store.Subscription) protocol.SubscriptionMeta {
	return protocol.SubscriptionMeta{
		ID:                 p.ID,
		Name:               p.Name,
		Provider:           p.Provider,
		AuthType:           p.AuthType,
		ExpiresAt:          p.ExpiresAt,
		RefreshSupported:   p.RefreshSupported,
		Status:             p.Status,
		CooldownUntil:      p.CooldownUntil,
		CooldownReason:     p.CooldownReason,
		MaxConcurrentSlots: p.MaxConcurrentSlots,
		ActiveSlots:        p.ActiveSlots,
		CreatedAt:          p.CreatedAt,
		UpdatedAt:          p.UpdatedAt,
	}
}

// SealCredentialBundle JSON-encodes and encrypts bundle for subscription id: the
// sealed value opens only as that subscription's payload.
func (h *Hub) SealCredentialBundle(id string, bundle *protocol.CredentialBundle) (string, error) {
	if h == nil || h.secretBox == nil {
		return "", errors.New("the subscriptions' secret box is not initialized")
	}
	if bundle == nil {
		return "", errors.New("credential bundle is nil")
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		return "", fmt.Errorf("marshal credential bundle: %w", err)
	}
	sealed, err := h.secretBox.Seal(secrets.Subscription(id), string(raw))
	if err != nil {
		return "", fmt.Errorf("seal credential bundle: %w", err)
	}
	return sealed, nil
}

// OpenCredentialBundle decrypts and decodes a stored Subscription's encrypted
// payload. A payload sealed for another subscription fails with secrets.ErrWrongRecord.
func (h *Hub) OpenCredentialBundle(p store.Subscription) (*protocol.CredentialBundle, error) {
	if h == nil || h.secretBox == nil {
		return nil, errors.New("the subscriptions' secret box is not initialized")
	}
	if strings.TrimSpace(p.EncryptedPayload) == "" {
		return nil, errors.New("subscription has an empty encrypted payload")
	}
	pt, err := h.secretBox.Open(secrets.Subscription(p.ID), p.EncryptedPayload)
	if err != nil {
		return nil, fmt.Errorf("open the bundle of subscription %q: %w", p.Name, err)
	}
	var b protocol.CredentialBundle
	if err := json.Unmarshal([]byte(pt), &b); err != nil {
		return nil, fmt.Errorf("unmarshal credential bundle: %w", err)
	}
	return &b, nil
}

func (h *Hub) broadcastSubscriptionsChanged(ctx context.Context) {
	if h == nil || h.store == nil {
		return
	}
	subs, err := h.store.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil {
		return
	}
	metas := make([]protocol.SubscriptionMeta, 0, len(subs))
	for _, p := range subs {
		metas = append(metas, subscriptionToMeta(p))
	}
	h.broadcastFleetUpdate(protocol.FleetKindSubscriptions, metas)
	// The subscriptions are the fleet's accounts: their names, states and keepers follow.
	h.broadcastAccounts(ctx)
	h.assignKeepersSoon()
}

func (s *Server) registerSubscriptionRoutes() {
	s.mux.Handle("GET /api/subscriptions", s.requireBrowserAuth(s.handleListSubscriptions))
	s.mux.Handle("POST /api/subscriptions", s.requireBrowserAuth(s.handleCreateSubscription))
	s.mux.Handle("POST /api/subscriptions/import-from-machine", s.requireBrowserAuth(s.handleImportSubscriptionFromMachine))
	s.mux.Handle("GET /api/subscriptions/{id}", s.requireBrowserAuth(s.handleGetSubscription))
	s.mux.Handle("PATCH /api/subscriptions/{id}", s.requireBrowserAuth(s.handleUpdateSubscription))
	s.mux.Handle("DELETE /api/subscriptions/{id}", s.requireBrowserAuth(s.handleDeleteSubscription))
	s.mux.Handle("GET /api/agents/accounts", s.requireBrowserAuth(s.handleListAgentAccounts))
	s.mux.Handle("POST /api/agents/accounts/refresh", s.requireBrowserAuth(s.handleRefreshAgentAccounts))
	s.mux.Handle("PUT /api/agents/accounts/xai-management-key", s.requireBrowserAuth(s.handlePutXAIManagementKey))
	s.mux.Handle("DELETE /api/agents/accounts/xai-management-key", s.requireBrowserAuth(s.handleDeleteXAIManagementKey))
}

func (s *Server) handleListSubscriptions(w http.ResponseWriter, r *http.Request) {
	f := store.SubscriptionFilter{
		Provider: strings.TrimSpace(r.URL.Query().Get("provider")),
		Status:   protocol.SubscriptionStatus(strings.TrimSpace(r.URL.Query().Get("status"))),
	}
	subs, err := s.store.ListSubscriptions(r.Context(), f)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	metas := make([]protocol.SubscriptionMeta, 0, len(subs))
	for _, p := range subs {
		metas = append(metas, subscriptionToMeta(p))
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"subscriptions": metas})
}

func (s *Server) handleGetSubscription(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	p, err := s.store.GetSubscription(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "subscription not found"})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, subscriptionToMeta(p))
}

type createSubscriptionRequest struct {
	Name               string                        `json:"name"`
	Provider           string                        `json:"provider"`
	AuthType           protocol.SubscriptionAuthType `json:"auth_type"`
	APIKey             string                        `json:"api_key,omitempty"`
	Bundle             *protocol.CredentialBundle    `json:"bundle,omitempty"`
	ExpiresAt          *time.Time                    `json:"expires_at,omitempty"`
	RefreshSupported   bool                          `json:"refresh_supported,omitempty"`
	MaxConcurrentSlots int                           `json:"max_concurrent_slots,omitempty"`
}

func (s *Server) handleCreateSubscription(w http.ResponseWriter, r *http.Request) {
	var req createSubscriptionRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	req.AuthType = protocol.SubscriptionAuthType(strings.TrimSpace(string(req.AuthType)))
	if req.Name == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	if !isValidSubscriptionProvider(req.Provider) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported provider: " + req.Provider})
		return
	}
	if req.AuthType == "" {
		if strings.TrimSpace(req.APIKey) != "" {
			req.AuthType = protocol.SubscriptionAuthAPIKey
		} else {
			req.AuthType = protocol.SubscriptionAuthOAuthBundle
		}
	}
	if !isValidSubscriptionAuthType(req.AuthType) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported auth_type: " + string(req.AuthType)})
		return
	}

	bundle := req.Bundle
	if bundle == nil {
		bundle = &protocol.CredentialBundle{}
	}
	if apiKey := strings.TrimSpace(req.APIKey); apiKey != "" {
		if bundle.EnvVars == nil {
			bundle.EnvVars = map[string]string{}
		}
		envKey := knownSubscriptionProviders[req.Provider]
		bundle.EnvVars[envKey] = apiKey
	}
	if len(bundle.Files) == 0 && len(bundle.EnvVars) == 0 {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "api_key or bundle with files/env_vars is required"})
		return
	}

	id := store.NewSubscriptionID()
	sealed, err := s.hub.SealCredentialBundle(id, bundle)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	maxSlots := req.MaxConcurrentSlots
	if maxSlots <= 0 {
		maxSlots = 2
	}
	created, err := s.store.CreateSubscription(r.Context(), store.Subscription{
		ID:                 id,
		Name:               req.Name,
		Provider:           req.Provider,
		AuthType:           req.AuthType,
		EncryptedPayload:   sealed,
		ExpiresAt:          req.ExpiresAt,
		RefreshSupported:   req.RefreshSupported,
		Status:             protocol.SubscriptionStatusActive,
		MaxConcurrentSlots: maxSlots,
	})
	if errors.Is(err, store.ErrConflict) {
		hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastSubscriptionsChanged(r.Context())
	s.hub.agentUpdates.ReconcileFleet(r.Context())
	hubapi.WriteJSON(w, http.StatusCreated, subscriptionToMeta(created))
}

type updateSubscriptionRequest struct {
	Name               *string                      `json:"name,omitempty"`
	Status             *protocol.SubscriptionStatus `json:"status,omitempty"`
	CooldownUntil      *time.Time                   `json:"cooldown_until,omitempty"`
	ClearCooldown      bool                         `json:"clear_cooldown,omitempty"`
	CooldownReason     *string                      `json:"cooldown_reason,omitempty"`
	MaxConcurrentSlots *int                         `json:"max_concurrent_slots,omitempty"`
	APIKey             *string                      `json:"api_key,omitempty"`
	Bundle             *protocol.CredentialBundle   `json:"bundle,omitempty"`
	ExpiresAt          *time.Time                   `json:"expires_at,omitempty"`
}

func (s *Server) handleUpdateSubscription(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := s.store.GetSubscription(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "subscription not found"})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	var req updateSubscriptionRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var name string
	var status protocol.SubscriptionStatus
	if req.Name != nil {
		if name = strings.TrimSpace(*req.Name); name == "" {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "name cannot be empty"})
			return
		}
	}
	if req.Status != nil {
		if status = protocol.SubscriptionStatus(strings.TrimSpace(string(*req.Status))); !isValidSubscriptionStatus(status) {
			hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: " + string(status)})
			return
		}
	}
	if req.MaxConcurrentSlots != nil && *req.MaxConcurrentSlots < 1 {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "max_concurrent_slots must be >= 1"})
		return
	}
	// A new bundle is sealed for this subscription's id, which no update changes.
	var sealed string
	if req.Bundle != nil || (req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "") {
		bundle := req.Bundle
		if bundle == nil {
			bundle = &protocol.CredentialBundle{}
		}
		if req.APIKey != nil && strings.TrimSpace(*req.APIKey) != "" {
			if bundle.EnvVars == nil {
				bundle.EnvVars = map[string]string{}
			}
			bundle.EnvVars[knownSubscriptionProviders[existing.Provider]] = strings.TrimSpace(*req.APIKey)
		}
		if sealed, err = s.hub.SealCredentialBundle(existing.ID, bundle); err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	// Applied to the row as it is when written (store.MutateSubscription), so a
	// refresh, a run failure or a policy change landing meanwhile is kept.
	updated, err := store.MutateSubscription(r.Context(), s.store, existing.ID, func(p *store.Subscription) (bool, error) {
		if name != "" {
			p.Name = name
		}
		if status != "" {
			p.Status = status
			if status == protocol.SubscriptionStatusActive {
				p.CooldownUntil = nil
				p.CooldownReason = ""
			}
		}
		if req.ClearCooldown {
			p.CooldownUntil = nil
			p.CooldownReason = ""
			if p.Status == protocol.SubscriptionStatusCoolingDown {
				p.Status = protocol.SubscriptionStatusActive
			}
		}
		if req.CooldownUntil != nil {
			t := req.CooldownUntil.UTC()
			p.CooldownUntil = &t
		}
		if req.CooldownReason != nil {
			p.CooldownReason = strings.TrimSpace(*req.CooldownReason)
		}
		if req.MaxConcurrentSlots != nil {
			p.MaxConcurrentSlots = *req.MaxConcurrentSlots
		}
		if req.ExpiresAt != nil {
			t := req.ExpiresAt.UTC()
			p.ExpiresAt = &t
		}
		if sealed != "" {
			p.EncryptedPayload = sealed
			if p.Status == protocol.SubscriptionStatusExpired {
				p.Status = protocol.SubscriptionStatusActive
			}
		}
		p.UpdatedAt = time.Now().UTC()
		return true, nil
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrConflict):
			hubapi.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, store.ErrNotFound):
			hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "subscription not found"})
		default:
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	s.hub.broadcastSubscriptionsChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, subscriptionToMeta(updated))
}

func (s *Server) handleDeleteSubscription(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	err := s.store.DeleteSubscription(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "subscription not found"})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastSubscriptionsChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// onCredentialHarvestResult handles harvested credential bundles returned by a worker
// from either a relayed subscription sign-in (LoginID) or a host import request (RequestID).
// A result is taken only from the machine it was asked of: a sign-in result names a
// pending login on that machine, and the subscription it saves is the one that login was
// started for, never the name or provider the worker reports.
func (h *Hub) onCredentialHarvestResult(ctx context.Context, wc *workerConn, env protocol.Envelope) {
	res, err := protocol.DecodePayload[protocol.CredentialHarvestResult](env)
	if err != nil {
		return
	}
	if res.RequestID != "" {
		if a, ok := h.takeAutoHarvest(res.RequestID); ok {
			if a.workerID == wc.id {
				h.onDetectedSignIn(ctx, a, res)
			}
			return
		}
		h.mu.Lock()
		ch := h.harvestWaiters[res.RequestID]
		delete(h.harvestWaiters, res.RequestID)
		h.mu.Unlock()
		if ch != nil {
			select {
			case ch <- res:
			default:
			}
		}
		return
	}
	h.mu.RLock()
	ls := h.loginSessions[res.LoginID]
	h.mu.RUnlock()
	if res.LoginID == "" || ls == nil || ls.workerID != wc.id {
		h.logger.Warn("dropping a sign-in harvest no login on this machine asked for", "worker_id", wc.id, "login_id", res.LoginID)
		return
	}
	if res.Error != "" || len(res.Found) == 0 || res.Found[0].Bundle == nil {
		h.logger.Warn("subscription sign-in harvest failed", "login_id", res.LoginID, "provider", ls.provider, "err", res.Error)
		return
	}
	first := res.Found[0]
	if _, err := h.saveHarvestedSubscription(ctx, ls.subscriptionName, ls.provider, first.AuthType, first.Bundle, first.ExpiresAt, first.RefreshSupported, 2, harvestReplace); err != nil {
		h.logger.Warn("save harvested credential failed", "login_id", res.LoginID, "subscription", ls.subscriptionName, "err", err)
	}
}

// errSubscriptionKept is returned when harvestReviveExpired leaves a working, disabled
// or cooling-down subscription as it is.
var errSubscriptionKept = errors.New("subscription kept as it is")

// harvestUpsert says what a harvested sign-in does to a subscription of the same name.
type harvestUpsert int

const (
	// harvestReplace rotates the bundle and makes the subscription active: a person
	// signed it in, or imported it, by name.
	harvestReplace harvestUpsert = iota
	// harvestReviveExpired rotates the bundle only of an expired subscription: a sign-in
	// a machine merely reported must not undo a person's disable or a usage cooldown.
	harvestReviveExpired
)

// saveHarvestedSubscription keeps a harvested bundle as the subscription called name:
// a new one, or the existing one as upsert allows (errSubscriptionKept when it does not).
func (h *Hub) saveHarvestedSubscription(ctx context.Context, name, provider string, authType protocol.SubscriptionAuthType, bundle *protocol.CredentialBundle, exp *time.Time, refreshSupported bool, maxSlots int, upsert harvestUpsert) (store.Subscription, error) {
	name = strings.TrimSpace(name)
	provider = strings.ToLower(strings.TrimSpace(provider))
	if name == "" {
		name = provider + "-" + time.Now().UTC().Format("20060102-150405")
	}
	if !isValidSubscriptionProvider(provider) {
		return store.Subscription{}, fmt.Errorf("unsupported provider: %s", provider)
	}
	if authType == "" || !isValidSubscriptionAuthType(authType) {
		authType = protocol.SubscriptionAuthOAuthBundle
	}
	if maxSlots <= 0 {
		maxSlots = 2
	}
	// Upsert by name: if a subscription with this name already exists, rotate its bundle
	// and reactivate it. The bundle is sealed for the id of the row it is written to: the
	// existing subscription's, or the new subscription's id assigned here.
	if existing, err := h.store.GetSubscription(ctx, name); err == nil {
		sealed, err := h.SealCredentialBundle(existing.ID, bundle)
		if err != nil {
			return store.Subscription{}, err
		}
		written := false
		updated, err := store.MutateSubscription(ctx, h.store, existing.ID, func(p *store.Subscription) (bool, error) {
			switch upsert {
			case harvestReplace:
			case harvestReviveExpired:
				if p.Status != protocol.SubscriptionStatusExpired {
					return false, nil
				}
			}
			written = true
			p.Provider = provider
			p.AuthType = authType
			p.EncryptedPayload = sealed
			p.ExpiresAt = exp
			p.RefreshSupported = refreshSupported
			p.Status = protocol.SubscriptionStatusActive
			p.CooldownUntil = nil
			p.CooldownReason = ""
			p.UpdatedAt = time.Now().UTC()
			return true, nil
		})
		if err != nil {
			return store.Subscription{}, err
		}
		if !written {
			return updated, errSubscriptionKept
		}
		h.broadcastSubscriptionsChanged(ctx)
		h.pushRefreshedCredential(ctx, updated.ID)
		return updated, nil
	}

	id := store.NewSubscriptionID()
	sealed, err := h.SealCredentialBundle(id, bundle)
	if err != nil {
		return store.Subscription{}, err
	}
	created, err := h.store.CreateSubscription(ctx, store.Subscription{
		ID:                 id,
		Name:               name,
		Provider:           provider,
		AuthType:           authType,
		EncryptedPayload:   sealed,
		ExpiresAt:          exp,
		RefreshSupported:   refreshSupported,
		Status:             protocol.SubscriptionStatusActive,
		MaxConcurrentSlots: maxSlots,
	})
	if err != nil {
		return store.Subscription{}, err
	}
	h.broadcastSubscriptionsChanged(ctx)
	h.agentUpdates.ReconcileFleet(ctx)
	return created, nil
}

type importSubscriptionFromMachineRequest struct {
	WorkerID           string `json:"worker_id"`
	Provider           string `json:"provider"`
	Name               string `json:"name"`
	MaxConcurrentSlots int    `json:"max_concurrent_slots,omitempty"`
}

func (s *Server) handleImportSubscriptionFromMachine(w http.ResponseWriter, r *http.Request) {
	var req importSubscriptionFromMachineRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	req.Name = strings.TrimSpace(req.Name)
	req.WorkerID = strings.TrimSpace(req.WorkerID)
	if !isValidSubscriptionProvider(req.Provider) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported provider: " + req.Provider})
		return
	}
	if req.Name == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}

	var wc *workerConn
	if req.WorkerID == "" {
		s.hub.mu.RLock()
		for _, c := range s.hub.workers {
			wc = c
			break
		}
		s.hub.mu.RUnlock()
	} else {
		s.hub.mu.RLock()
		wc = s.hub.workers[req.WorkerID]
		s.hub.mu.RUnlock()
		if wc == nil {
			resolved := ids.Resolve(r.Context(), s.store, ids.Machine, req.WorkerID)
			s.hub.mu.RLock()
			wc = s.hub.workers[resolved]
			s.hub.mu.RUnlock()
		}
	}
	if wc == nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "target worker is not connected"})
		return
	}

	reqID := ids.UUID()
	ch := make(chan protocol.CredentialHarvestResult, 1)
	s.hub.mu.Lock()
	if s.hub.harvestWaiters == nil {
		s.hub.harvestWaiters = map[string]chan protocol.CredentialHarvestResult{}
	}
	s.hub.harvestWaiters[reqID] = ch
	s.hub.mu.Unlock()
	defer func() {
		s.hub.mu.Lock()
		delete(s.hub.harvestWaiters, reqID)
		s.hub.mu.Unlock()
	}()

	if !s.hub.sendWorkerJSON(wc, protocol.MsgCredentialHarvestRequest, protocol.CredentialHarvestRequest{
		RequestID: reqID,
		Provider:  req.Provider,
	}) {
		hubapi.WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "worker outbound queue full"})
		return
	}

	select {
	case res := <-ch:
		if res.Error != "" {
			hubapi.WriteJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": res.Error})
			return
		}
		if len(res.Found) == 0 || res.Found[0].Bundle == nil {
			hubapi.WriteJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "worker returned empty credential bundle"})
			return
		}
		first := res.Found[0]
		saved, err := s.hub.saveHarvestedSubscription(r.Context(), req.Name, req.Provider, first.AuthType, first.Bundle, first.ExpiresAt, first.RefreshSupported, req.MaxConcurrentSlots, harvestReplace)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		hubapi.WriteJSON(w, http.StatusCreated, subscriptionToMeta(saved))
	case <-time.After(15 * time.Second):
		hubapi.WriteJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "timed out waiting for worker credential harvest"})
	case <-r.Context().Done():
		hubapi.WriteJSON(w, http.StatusRequestTimeout, map[string]string{"error": "request canceled"})
	}
}
