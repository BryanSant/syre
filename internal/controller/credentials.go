package controller

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
)

// knownVaultProviders maps each agent CLI a person can add a subscription for to its
// primary API-key env var. (The mock engine's subscriptions are seeded by the hub.)
var knownVaultProviders = map[string]string{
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

func isValidVaultProvider(p string) bool {
	_, ok := knownVaultProviders[p]
	return ok
}

func isValidCredAuthType(t string) bool {
	switch t {
	case store.CredAuthOAuthBundle, store.CredAuthDeviceFlow, store.CredAuthAPIKey:
		return true
	default:
		return false
	}
}

func isValidCredStatus(st string) bool {
	switch st {
	case store.CredStatusActive, store.CredStatusCoolingDown, store.CredStatusExpired, store.CredStatusDisabled:
		return true
	default:
		return false
	}
}

func credentialProfileToMeta(p store.CredentialProfile) protocol.CredentialProfileMeta {
	return protocol.CredentialProfileMeta{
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

// SealCredentialBundle JSON-encodes and encrypts bundle for credential profile id: the
// sealed value opens only as that profile's payload.
func (h *Hub) SealCredentialBundle(id string, bundle *protocol.CredentialBundle) (string, error) {
	if h == nil || h.secretBox == nil {
		return "", errors.New("credential vault secret box is not initialized")
	}
	if bundle == nil {
		return "", errors.New("credential bundle is nil")
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		return "", fmt.Errorf("marshal credential bundle: %w", err)
	}
	sealed, err := h.secretBox.Seal(secrets.CredentialProfile(id), string(raw))
	if err != nil {
		return "", fmt.Errorf("seal credential bundle: %w", err)
	}
	return sealed, nil
}

// OpenCredentialBundle decrypts and decodes a stored CredentialProfile's encrypted
// payload. A payload sealed for another profile fails with secrets.ErrWrongRecord.
func (h *Hub) OpenCredentialBundle(p store.CredentialProfile) (*protocol.CredentialBundle, error) {
	if h == nil || h.secretBox == nil {
		return nil, errors.New("credential vault secret box is not initialized")
	}
	if strings.TrimSpace(p.EncryptedPayload) == "" {
		return nil, errors.New("credential profile has empty encrypted payload")
	}
	pt, err := h.secretBox.Open(secrets.CredentialProfile(p.ID), p.EncryptedPayload)
	if err != nil {
		return nil, fmt.Errorf("open the bundle of subscription %q: %w", p.Name, err)
	}
	var b protocol.CredentialBundle
	if err := json.Unmarshal([]byte(pt), &b); err != nil {
		return nil, fmt.Errorf("unmarshal credential bundle: %w", err)
	}
	return &b, nil
}

func (h *Hub) broadcastCredentialsChanged(ctx context.Context) {
	if h == nil || h.store == nil {
		return
	}
	profiles, err := h.store.ListCredentialProfiles(ctx, store.CredentialProfileFilter{})
	if err != nil {
		return
	}
	metas := make([]protocol.CredentialProfileMeta, 0, len(profiles))
	for _, p := range profiles {
		metas = append(metas, credentialProfileToMeta(p))
	}
	h.broadcastFleetUpdate(protocol.FleetKindCredentials, metas)
	// The subscriptions are the fleet's accounts: their names, states and keepers follow.
	h.broadcastAccounts(ctx)
	h.assignKeepersSoon()
}

func (s *Server) registerCredentialRoutes() {
	s.mux.Handle("GET /api/credentials", s.requireBrowserAuth(s.handleListCredentials))
	s.mux.Handle("POST /api/credentials", s.requireBrowserAuth(s.handleCreateCredential))
	s.mux.Handle("POST /api/credentials/import-from-worker", s.requireBrowserAuth(s.handleImportCredentialFromWorker))
	s.mux.Handle("GET /api/credentials/{id}", s.requireBrowserAuth(s.handleGetCredential))
	s.mux.Handle("PATCH /api/credentials/{id}", s.requireBrowserAuth(s.handleUpdateCredential))
	s.mux.Handle("DELETE /api/credentials/{id}", s.requireBrowserAuth(s.handleDeleteCredential))
}

func (s *Server) handleListCredentials(w http.ResponseWriter, r *http.Request) {
	f := store.CredentialProfileFilter{
		Provider: strings.TrimSpace(r.URL.Query().Get("provider")),
		Status:   strings.TrimSpace(r.URL.Query().Get("status")),
	}
	profiles, err := s.store.ListCredentialProfiles(r.Context(), f)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	metas := make([]protocol.CredentialProfileMeta, 0, len(profiles))
	for _, p := range profiles {
		metas = append(metas, credentialProfileToMeta(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{"credentials": metas})
}

func (s *Server) handleGetCredential(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	p, err := s.store.GetCredentialProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "credential profile not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, credentialProfileToMeta(p))
}

type createCredentialRequest struct {
	Name               string                     `json:"name"`
	Provider           string                     `json:"provider"`
	AuthType           string                     `json:"auth_type"`
	APIKey             string                     `json:"api_key,omitempty"`
	Bundle             *protocol.CredentialBundle `json:"bundle,omitempty"`
	ExpiresAt          *time.Time                 `json:"expires_at,omitempty"`
	RefreshSupported   bool                       `json:"refresh_supported,omitempty"`
	MaxConcurrentSlots int                        `json:"max_concurrent_slots,omitempty"`
}

func (s *Server) handleCreateCredential(w http.ResponseWriter, r *http.Request) {
	var req createCredentialRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	req.AuthType = strings.TrimSpace(req.AuthType)
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}
	if !isValidVaultProvider(req.Provider) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported provider: " + req.Provider})
		return
	}
	if req.AuthType == "" {
		if strings.TrimSpace(req.APIKey) != "" {
			req.AuthType = store.CredAuthAPIKey
		} else {
			req.AuthType = store.CredAuthOAuthBundle
		}
	}
	if !isValidCredAuthType(req.AuthType) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported auth_type: " + req.AuthType})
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
		envKey := knownVaultProviders[req.Provider]
		bundle.EnvVars[envKey] = apiKey
	}
	if len(bundle.Files) == 0 && len(bundle.EnvVars) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "api_key or bundle with files/env_vars is required"})
		return
	}

	id := store.NewCredentialProfileID()
	sealed, err := s.hub.SealCredentialBundle(id, bundle)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	maxSlots := req.MaxConcurrentSlots
	if maxSlots <= 0 {
		maxSlots = 2
	}
	created, err := s.store.CreateCredentialProfile(r.Context(), store.CredentialProfile{
		ID:                 id,
		Name:               req.Name,
		Provider:           req.Provider,
		AuthType:           req.AuthType,
		EncryptedPayload:   sealed,
		ExpiresAt:          req.ExpiresAt,
		RefreshSupported:   req.RefreshSupported,
		Status:             store.CredStatusActive,
		MaxConcurrentSlots: maxSlots,
	})
	if errors.Is(err, store.ErrConflict) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastCredentialsChanged(r.Context())
	writeJSON(w, http.StatusCreated, credentialProfileToMeta(created))
}

type updateCredentialRequest struct {
	Name               *string                    `json:"name,omitempty"`
	Status             *string                    `json:"status,omitempty"`
	CooldownUntil      *time.Time                 `json:"cooldown_until,omitempty"`
	ClearCooldown      bool                       `json:"clear_cooldown,omitempty"`
	CooldownReason     *string                    `json:"cooldown_reason,omitempty"`
	MaxConcurrentSlots *int                       `json:"max_concurrent_slots,omitempty"`
	APIKey             *string                    `json:"api_key,omitempty"`
	Bundle             *protocol.CredentialBundle `json:"bundle,omitempty"`
	ExpiresAt          *time.Time                 `json:"expires_at,omitempty"`
}

func (s *Server) handleUpdateCredential(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	existing, err := s.store.GetCredentialProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "credential profile not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	var req updateCredentialRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	var name, status string
	if req.Name != nil {
		if name = strings.TrimSpace(*req.Name); name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name cannot be empty"})
			return
		}
	}
	if req.Status != nil {
		if status = strings.TrimSpace(*req.Status); !isValidCredStatus(status) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status: " + status})
			return
		}
	}
	if req.MaxConcurrentSlots != nil && *req.MaxConcurrentSlots < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "max_concurrent_slots must be >= 1"})
		return
	}
	// A new bundle is sealed for this profile's id, which no update changes.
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
			bundle.EnvVars[knownVaultProviders[existing.Provider]] = strings.TrimSpace(*req.APIKey)
		}
		if sealed, err = s.hub.SealCredentialBundle(existing.ID, bundle); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}

	// Applied to the row as it is when written (store.MutateCredentialProfile), so a
	// refresh, a run failure or a policy change landing meanwhile is kept.
	updated, err := store.MutateCredentialProfile(r.Context(), s.store, existing.ID, func(p *store.CredentialProfile) (bool, error) {
		if name != "" {
			p.Name = name
		}
		if status != "" {
			p.Status = status
			if status == store.CredStatusActive {
				p.CooldownUntil = nil
				p.CooldownReason = ""
			}
		}
		if req.ClearCooldown {
			p.CooldownUntil = nil
			p.CooldownReason = ""
			if p.Status == store.CredStatusCoolingDown {
				p.Status = store.CredStatusActive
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
			if p.Status == store.CredStatusExpired {
				p.Status = store.CredStatusActive
			}
		}
		p.UpdatedAt = time.Now().UTC()
		return true, nil
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrConflict):
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		case errors.Is(err, store.ErrNotFound):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "credential profile not found"})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	s.hub.broadcastCredentialsChanged(r.Context())
	writeJSON(w, http.StatusOK, credentialProfileToMeta(updated))
}

func (s *Server) handleDeleteCredential(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	err := s.store.DeleteCredentialProfile(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "credential profile not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.hub.broadcastCredentialsChanged(r.Context())
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// onCredentialHarvestResult handles harvested credential bundles returned by a worker
// from either a relayed vault onboarding session (LoginID) or a host import request (RequestID).
func (h *Hub) onCredentialHarvestResult(ctx context.Context, _ *workerConn, env protocol.Envelope) {
	res, err := protocol.DecodePayload[protocol.CredentialHarvestResult](env)
	if err != nil {
		return
	}
	if a, ok := h.takeAutoHarvest(res.RequestID); ok && res.RequestID != "" {
		h.onDetectedSignIn(ctx, a, res)
		return
	}
	if res.RequestID != "" {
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
	if res.Error != "" || res.Bundle == nil {
		h.logger.Warn("vault onboarding harvest failed", "login_id", res.LoginID, "provider", res.Provider, "err", res.Error)
		return
	}
	if _, err := h.saveHarvestedCredential(ctx, res.ProfileName, res.Provider, res.AuthType, res.Bundle, res.ExpiresAt, res.RefreshSupported, 2); err != nil {
		h.logger.Warn("save harvested credential failed", "login_id", res.LoginID, "profile", res.ProfileName, "err", err)
	}
}

func (h *Hub) saveHarvestedCredential(ctx context.Context, name, provider, authType string, bundle *protocol.CredentialBundle, exp *time.Time, refreshSupported bool, maxSlots int) (store.CredentialProfile, error) {
	name = strings.TrimSpace(name)
	provider = strings.ToLower(strings.TrimSpace(provider))
	if name == "" {
		name = provider + "-" + time.Now().UTC().Format("20060102-150405")
	}
	if !isValidVaultProvider(provider) {
		return store.CredentialProfile{}, fmt.Errorf("unsupported provider: %s", provider)
	}
	if authType == "" || !isValidCredAuthType(authType) {
		authType = store.CredAuthOAuthBundle
	}
	if maxSlots <= 0 {
		maxSlots = 2
	}
	// Upsert by name: if a profile with this name already exists, rotate its bundle and
	// reactivate it. The bundle is sealed for the id of the row it is written to: the
	// existing profile's, or the new profile's id assigned here.
	if existing, err := h.store.GetCredentialProfile(ctx, name); err == nil {
		sealed, err := h.SealCredentialBundle(existing.ID, bundle)
		if err != nil {
			return store.CredentialProfile{}, err
		}
		updated, err := store.MutateCredentialProfile(ctx, h.store, existing.ID, func(p *store.CredentialProfile) (bool, error) {
			p.Provider = provider
			p.AuthType = authType
			p.EncryptedPayload = sealed
			p.ExpiresAt = exp
			p.RefreshSupported = refreshSupported
			p.Status = store.CredStatusActive
			p.CooldownUntil = nil
			p.CooldownReason = ""
			p.UpdatedAt = time.Now().UTC()
			return true, nil
		})
		if err != nil {
			return store.CredentialProfile{}, err
		}
		h.broadcastCredentialsChanged(ctx)
		h.pushRefreshedCredential(ctx, updated.ID)
		return updated, nil
	}

	id := store.NewCredentialProfileID()
	sealed, err := h.SealCredentialBundle(id, bundle)
	if err != nil {
		return store.CredentialProfile{}, err
	}
	created, err := h.store.CreateCredentialProfile(ctx, store.CredentialProfile{
		ID:                 id,
		Name:               name,
		Provider:           provider,
		AuthType:           authType,
		EncryptedPayload:   sealed,
		ExpiresAt:          exp,
		RefreshSupported:   refreshSupported,
		Status:             store.CredStatusActive,
		MaxConcurrentSlots: maxSlots,
	})
	if err != nil {
		return store.CredentialProfile{}, err
	}
	h.broadcastCredentialsChanged(ctx)
	return created, nil
}

type importCredentialFromWorkerRequest struct {
	WorkerID           string `json:"worker_id"`
	Provider           string `json:"provider"`
	Name               string `json:"name"`
	MaxConcurrentSlots int    `json:"max_concurrent_slots,omitempty"`
}

func (s *Server) handleImportCredentialFromWorker(w http.ResponseWriter, r *http.Request) {
	var req importCredentialFromWorkerRequest
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	req.Name = strings.TrimSpace(req.Name)
	req.WorkerID = strings.TrimSpace(req.WorkerID)
	if !isValidVaultProvider(req.Provider) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported provider: " + req.Provider})
		return
	}
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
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
			resolved := resolveRef(r.Context(), s.store, ids.Machine, req.WorkerID)
			s.hub.mu.RLock()
			wc = s.hub.workers[resolved]
			s.hub.mu.RUnlock()
		}
	}
	if wc == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "target worker is not connected"})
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
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "worker outbound queue full"})
		return
	}

	select {
	case res := <-ch:
		if res.Error != "" {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": res.Error})
			return
		}
		if res.Bundle == nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "worker returned empty credential bundle"})
			return
		}
		saved, err := s.hub.saveHarvestedCredential(r.Context(), req.Name, req.Provider, res.AuthType, res.Bundle, res.ExpiresAt, res.RefreshSupported, req.MaxConcurrentSlots)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusCreated, credentialProfileToMeta(saved))
	case <-time.After(15 * time.Second):
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "timed out waiting for worker credential harvest"})
	case <-r.Context().Done():
		writeJSON(w, http.StatusRequestTimeout, map[string]string{"error": "request canceled"})
	}
}
