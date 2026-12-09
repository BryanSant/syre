package subscription

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The subscriptions' REST API (/api/subscriptions). The controller mounts these
// handlers behind browser auth.

// HandleList serves GET /api/subscriptions[?provider=&status=]: metadata only.
func (s *Service) HandleList(w http.ResponseWriter, r *http.Request) {
	f := store.SubscriptionFilter{
		Provider: strings.TrimSpace(r.URL.Query().Get("provider")),
		Status:   protocol.SubscriptionStatus(strings.TrimSpace(r.URL.Query().Get("status"))),
	}
	subs, err := s.st.ListSubscriptions(r.Context(), f)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	metas := make([]protocol.SubscriptionMeta, 0, len(subs))
	for _, p := range subs {
		metas = append(metas, toMeta(p))
	}
	hubapi.WriteJSON(w, http.StatusOK, map[string]any{"subscriptions": metas})
}

// HandleGet serves GET /api/subscriptions/{id}.
func (s *Service) HandleGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	p, err := s.st.GetSubscription(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "subscription not found"})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	hubapi.WriteJSON(w, http.StatusOK, toMeta(p))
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

// HandleCreate serves POST /api/subscriptions: an API key or a bundle, sealed for the
// new subscription's id.
func (s *Service) HandleCreate(w http.ResponseWriter, r *http.Request) {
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
	if !isValidProvider(req.Provider) {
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
	if !isValidAuthType(req.AuthType) {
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
		envKey := knownProviders[req.Provider]
		bundle.EnvVars[envKey] = apiKey
	}
	if len(bundle.Files) == 0 && len(bundle.EnvVars) == 0 {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "api_key or bundle with files/env_vars is required"})
		return
	}

	id := store.NewSubscriptionID()
	sealed, err := s.SealCredentialBundle(id, bundle)
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	maxSlots := req.MaxConcurrentSlots
	if maxSlots <= 0 {
		maxSlots = 2
	}
	created, err := s.st.CreateSubscription(r.Context(), store.Subscription{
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
	s.BroadcastChanged(r.Context())
	s.onAdded(r.Context())
	hubapi.WriteJSON(w, http.StatusCreated, toMeta(created))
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

// HandleUpdate serves PATCH /api/subscriptions/{id}.
func (s *Service) HandleUpdate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := s.st.GetSubscription(r.Context(), id)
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
		if status = protocol.SubscriptionStatus(strings.TrimSpace(string(*req.Status))); !isValidStatus(status) {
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
			bundle.EnvVars[knownProviders[existing.Provider]] = strings.TrimSpace(*req.APIKey)
		}
		if sealed, err = s.SealCredentialBundle(existing.ID, bundle); err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	// Applied to the row as it is when written (store.MutateSubscription), so a
	// refresh, a run failure or a policy change landing meanwhile is kept.
	updated, err := store.MutateSubscription(r.Context(), s.st, existing.ID, func(p *store.Subscription) (bool, error) {
		req.apply(p, name, status, sealed)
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
	s.BroadcastChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, toMeta(updated))
}

// apply writes the update onto p, the row as it is now: name and status when set
// (validated by the caller), the cooldown, slots and expiry, and a new sealed bundle,
// which revives an expired subscription.
func (req updateSubscriptionRequest) apply(p *store.Subscription, name string, status protocol.SubscriptionStatus, sealed string) {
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
}

// HandleDelete serves DELETE /api/subscriptions/{id}.
func (s *Service) HandleDelete(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	err := s.st.DeleteSubscription(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		hubapi.WriteJSON(w, http.StatusNotFound, map[string]string{"error": "subscription not found"})
		return
	}
	if err != nil {
		hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.BroadcastChanged(r.Context())
	hubapi.WriteJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

type importSubscriptionFromMachineRequest struct {
	WorkerID           string `json:"worker_id"`
	Provider           string `json:"provider"`
	Name               string `json:"name"`
	MaxConcurrentSlots int    `json:"max_concurrent_slots,omitempty"`
}

// HandleImportFromMachine serves POST /api/subscriptions/import-from-machine: it asks a
// connected machine (the one named, else any) for its sign-in of an agent and keeps it
// as the subscription named.
func (s *Service) HandleImportFromMachine(w http.ResponseWriter, r *http.Request) {
	var req importSubscriptionFromMachineRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	req.Name = strings.TrimSpace(req.Name)
	req.WorkerID = strings.TrimSpace(req.WorkerID)
	if !isValidProvider(req.Provider) {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported provider: " + req.Provider})
		return
	}
	if req.Name == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}

	machine := s.machines.AnyLinked()
	if req.WorkerID != "" {
		machine = s.linkedMachine(r.Context(), req.WorkerID)
	}
	if machine == "" {
		hubapi.WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "target worker is not connected"})
		return
	}

	reqID := ids.UUID()
	ch := make(chan protocol.CredentialHarvestResult, 1)
	s.mu.Lock()
	s.harvestWaiters[reqID] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.harvestWaiters, reqID)
		s.mu.Unlock()
	}()

	if s.links.Send(machine, protocol.MsgCredentialHarvestRequest, protocol.CredentialHarvestRequest{
		RequestID: reqID,
		Provider:  req.Provider,
	}) != nil {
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
		saved, err := s.SaveHarvested(r.Context(), req.Name, req.Provider, first, req.MaxConcurrentSlots, HarvestReplace)
		if err != nil {
			hubapi.WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		hubapi.WriteJSON(w, http.StatusCreated, toMeta(saved))
	case <-time.After(15 * time.Second):
		hubapi.WriteJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "timed out waiting for worker credential harvest"})
	case <-r.Context().Done():
		hubapi.WriteJSON(w, http.StatusRequestTimeout, map[string]string{"error": "request canceled"})
	}
}

// linkedMachine is the connected machine ref names (its id, else the id its sid or
// name resolves to), or "" when that machine is not connected.
func (s *Service) linkedMachine(ctx context.Context, ref string) string {
	if s.links.Linked(ref) {
		return ref
	}
	if id := ids.Resolve(ctx, s.st, ids.Machine, ref); s.links.Linked(id) {
		return id
	}
	return ""
}
