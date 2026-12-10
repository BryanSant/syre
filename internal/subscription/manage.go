package subscription

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/hubapi"
	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// The subscriptions as a person manages them (subscriptionhttp serves them). Store
// errors are returned as they are (store.ErrNotFound, store.ErrConflict); a refused
// request matches ErrInvalid.

var (
	// ErrInvalid: the request itself is wrong; the error says how.
	ErrInvalid = hubapi.NewError(hubapi.Invalid, "invalid request")
	// ErrMachineBusy: the machine asked did not take the request (its queue is full).
	ErrMachineBusy = hubapi.NewError(hubapi.Unavailable, "worker outbound queue full")
	// ErrHarvest: the machine answered without a sign-in to keep; the error says why.
	ErrHarvest = errors.New("credential harvest failed")
	// ErrHarvestTimeout: the machine did not answer in time.
	ErrHarvestTimeout = errors.New("timed out waiting for worker credential harvest")
	// ErrHarvestCanceled: the caller stopped waiting.
	ErrHarvestCanceled = errors.New("request canceled")
)

// invalid is a refused request: its message is msg, and it matches ErrInvalid.
type invalid string

func (e invalid) Error() string { return string(e) }
func (invalid) Unwrap() error   { return ErrInvalid }

// harvestFailed is a machine's answer with nothing to keep: it matches ErrHarvest.
type harvestFailed string

func (e harvestFailed) Error() string { return string(e) }
func (harvestFailed) Unwrap() error   { return ErrHarvest }

// Subscriptions lists the subscriptions f selects: metadata only.
func (s *Service) Subscriptions(ctx context.Context, f store.SubscriptionFilter) ([]protocol.SubscriptionMeta, error) {
	subs, err := s.st.ListSubscriptions(ctx, f)
	if err != nil {
		return nil, err
	}
	return s.metas(ctx, subs), nil
}

// Subscription is subscription id's metadata.
func (s *Service) Subscription(ctx context.Context, id string) (protocol.SubscriptionMeta, error) {
	p, err := s.st.GetSubscription(ctx, id)
	if err != nil {
		return protocol.SubscriptionMeta{}, err
	}
	return s.meta(ctx, p), nil
}

// CreateSubscriptionRequest is a new subscription: a secret (a long-lived token or an
// API key, which the hub tells apart), or a sign-in's bundle.
type CreateSubscriptionRequest struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	// Secret is a long-lived token or an API key, pasted as the provider gave it.
	Secret string                     `json:"secret,omitempty"`
	Bundle *protocol.CredentialBundle `json:"bundle,omitempty"`
	// ExpiresAt is when the sign-in ends. Unset for a secret whose kind has a fixed
	// lifetime: it is taken to be made now.
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
	RefreshSupported   bool       `json:"refresh_supported,omitempty"`
	MaxConcurrentSlots int        `json:"max_concurrent_slots,omitempty"`
}

// secretSignIn is the bundle, kind and end of secret for provider: expires when given,
// else the kind's lifetime from now.
func secretSignIn(provider, secret string, expires *time.Time) (*protocol.CredentialBundle, protocol.SubscriptionAuthType, *time.Time, error) {
	bundle, kind, err := providers.SecretBundle(provider, secret)
	if err != nil {
		return nil, "", nil, invalid(err.Error())
	}
	if expires == nil && kind.Lifetime > 0 {
		t := time.Now().UTC().Add(kind.Lifetime)
		expires = &t
	}
	return bundle, kind.AuthType, expires, nil
}

// CreateSubscription stores req, its secret or bundle sealed for the new
// subscription's id, and tells the browsers.
func (s *Service) CreateSubscription(ctx context.Context, req CreateSubscriptionRequest) (protocol.SubscriptionMeta, error) {
	req.Name = strings.TrimSpace(req.Name)
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	if req.Name == "" {
		return protocol.SubscriptionMeta{}, invalid("name is required")
	}
	if !isValidProvider(req.Provider) {
		return protocol.SubscriptionMeta{}, invalid("unsupported provider: " + req.Provider)
	}
	bundle, authType, expires, refresh := req.Bundle, protocol.SubscriptionAuthOAuthBundle, req.ExpiresAt, req.RefreshSupported
	switch {
	case strings.TrimSpace(req.Secret) != "" && bundle != nil:
		return protocol.SubscriptionMeta{}, invalid("give a secret or a bundle, not both")
	case strings.TrimSpace(req.Secret) != "":
		var err error
		if bundle, authType, expires, err = secretSignIn(req.Provider, req.Secret, req.ExpiresAt); err != nil {
			return protocol.SubscriptionMeta{}, err
		}
		refresh = false
	case bundle == nil || len(bundle.Files) == 0 && len(bundle.EnvVars) == 0:
		return protocol.SubscriptionMeta{}, invalid("a secret or a bundle with files or env_vars is required")
	}

	id := store.NewSubscriptionID()
	sealed, err := s.SealCredentialBundle(id, bundle)
	if err != nil {
		return protocol.SubscriptionMeta{}, err
	}

	maxSlots := req.MaxConcurrentSlots
	if maxSlots <= 0 {
		maxSlots = 2
	}
	created, err := s.st.CreateSubscription(ctx, store.Subscription{
		ID:                 id,
		Name:               req.Name,
		Provider:           req.Provider,
		AuthType:           authType,
		EncryptedPayload:   sealed,
		ExpiresAt:          expires,
		RefreshSupported:   refresh,
		Status:             protocol.SubscriptionStatusActive,
		MaxConcurrentSlots: maxSlots,
	})
	if err != nil {
		return protocol.SubscriptionMeta{}, err
	}
	s.BroadcastChanged(ctx)
	s.OrderByUse(ctx)
	s.onAdded(ctx)
	return s.meta(ctx, created), nil
}

// UpdateSubscriptionRequest changes the fields of a subscription that are set.
type UpdateSubscriptionRequest struct {
	Name               *string                      `json:"name,omitempty"`
	Status             *protocol.SubscriptionStatus `json:"status,omitempty"`
	CooldownUntil      *time.Time                   `json:"cooldown_until,omitempty"`
	ClearCooldown      bool                         `json:"clear_cooldown,omitempty"`
	CooldownReason     *string                      `json:"cooldown_reason,omitempty"`
	MaxConcurrentSlots *int                         `json:"max_concurrent_slots,omitempty"`
	// DefaultModel and DefaultEffort are what work on the subscription runs with when
	// nothing names a model ("" = the agent's own default).
	DefaultModel  *string `json:"default_model,omitempty"`
	DefaultEffort *string `json:"default_effort,omitempty"`
	// Secret replaces the subscription's sign-in with a long-lived token or an API key.
	Secret    *string                    `json:"secret,omitempty"`
	Bundle    *protocol.CredentialBundle `json:"bundle,omitempty"`
	ExpiresAt *time.Time                 `json:"expires_at,omitempty"`
}

// UpdateSubscription applies req to subscription id and tells the browsers.
func (s *Service) UpdateSubscription(ctx context.Context, id string, req UpdateSubscriptionRequest) (protocol.SubscriptionMeta, error) {
	existing, err := s.st.GetSubscription(ctx, id)
	if err != nil {
		return protocol.SubscriptionMeta{}, err
	}
	var name string
	var status protocol.SubscriptionStatus
	if req.Name != nil {
		if name = strings.TrimSpace(*req.Name); name == "" {
			return protocol.SubscriptionMeta{}, invalid("name cannot be empty")
		}
	}
	if req.Status != nil {
		if status = protocol.SubscriptionStatus(strings.TrimSpace(string(*req.Status))); !isValidStatus(status) {
			return protocol.SubscriptionMeta{}, invalid("invalid status: " + string(status))
		}
	}
	if req.MaxConcurrentSlots != nil && *req.MaxConcurrentSlots < 1 {
		return protocol.SubscriptionMeta{}, invalid("max_concurrent_slots must be >= 1")
	}
	// A new bundle is sealed for this subscription's id, which no update changes. A new
	// secret also sets how the subscription signs in and, unless given, when it ends.
	var sealed string
	var authType protocol.SubscriptionAuthType
	bundle := req.Bundle
	if req.Secret != nil && strings.TrimSpace(*req.Secret) != "" {
		if bundle != nil {
			return protocol.SubscriptionMeta{}, invalid("give a secret or a bundle, not both")
		}
		if bundle, authType, req.ExpiresAt, err = secretSignIn(existing.Provider, *req.Secret, req.ExpiresAt); err != nil {
			return protocol.SubscriptionMeta{}, err
		}
	}
	if bundle != nil {
		if sealed, err = s.SealCredentialBundle(existing.ID, bundle); err != nil {
			return protocol.SubscriptionMeta{}, err
		}
	}

	// Applied to the row as it is when written (store.MutateSubscription), so a
	// refresh, a run failure or a policy change landing meanwhile is kept.
	updated, err := store.MutateSubscription(ctx, s.st, existing.ID, func(p *store.Subscription) (bool, error) {
		req.apply(p, name, status, sealed)
		if authType != "" {
			p.AuthType, p.RefreshSupported = authType, false
			if req.ExpiresAt == nil {
				p.ExpiresAt = nil
			}
		}
		return true, nil
	})
	if err != nil {
		return protocol.SubscriptionMeta{}, err
	}
	s.BroadcastChanged(ctx)
	if req.DefaultModel != nil || req.DefaultEffort != nil || req.Status != nil {
		s.orchestratorChanged(ctx)
	}
	return s.meta(ctx, updated), nil
}

// apply writes the update onto p, the row as it is now: name and status when set
// (validated by the caller), the cooldown, slots and expiry, and a new sealed bundle,
// which revives an expired subscription.
func (req UpdateSubscriptionRequest) apply(p *store.Subscription, name string, status protocol.SubscriptionStatus, sealed string) {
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
	if req.DefaultModel != nil {
		p.DefaultModel = strings.TrimSpace(*req.DefaultModel)
		if p.DefaultModel == "" {
			p.DefaultEffort = ""
		}
	}
	if req.DefaultEffort != nil && p.DefaultModel != "" {
		p.DefaultEffort = strings.TrimSpace(*req.DefaultEffort)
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

// DeleteSubscription deletes subscription id and tells the browsers.
func (s *Service) DeleteSubscription(ctx context.Context, id string) error {
	if err := s.st.DeleteSubscription(ctx, id); err != nil {
		return err
	}
	s.BroadcastChanged(ctx)
	return nil
}

// ImportSubscriptionRequest asks a machine for its sign-in of an agent.
type ImportSubscriptionRequest struct {
	WorkerID           string `json:"worker_id"`
	Provider           string `json:"provider"`
	Name               string `json:"name"`
	MaxConcurrentSlots int    `json:"max_concurrent_slots,omitempty"`
}

// harvestTimeout is how long ImportFromMachine waits for the machine's answer.
const harvestTimeout = 15 * time.Second

// ImportFromMachine asks a connected machine (the one req names, else any) for its
// sign-in of an agent and keeps it as the subscription named. It fails with
// ErrMachineBusy, an error matching ErrHarvest, ErrHarvestTimeout or ErrHarvestCanceled
// when it gets nothing to keep.
func (s *Service) ImportFromMachine(ctx context.Context, req ImportSubscriptionRequest) (protocol.SubscriptionMeta, error) {
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	req.Name = strings.TrimSpace(req.Name)
	req.WorkerID = strings.TrimSpace(req.WorkerID)
	if !isValidProvider(req.Provider) {
		return protocol.SubscriptionMeta{}, invalid("unsupported provider: " + req.Provider)
	}
	if req.Name == "" {
		return protocol.SubscriptionMeta{}, invalid("name is required")
	}

	machine := s.machines.AnyLinked()
	if req.WorkerID != "" {
		machine = s.linkedMachine(ctx, req.WorkerID)
	}
	if machine == "" {
		return protocol.SubscriptionMeta{}, invalid("target worker is not connected")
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
		return protocol.SubscriptionMeta{}, ErrMachineBusy
	}

	select {
	case res := <-ch:
		if res.Error != "" {
			return protocol.SubscriptionMeta{}, harvestFailed(res.Error)
		}
		if len(res.Found) == 0 || res.Found[0].Bundle == nil {
			return protocol.SubscriptionMeta{}, harvestFailed("worker returned empty credential bundle")
		}
		saved, err := s.SaveHarvested(ctx, req.Name, req.Provider, res.Found[0], req.MaxConcurrentSlots, HarvestReplace)
		if err != nil {
			return protocol.SubscriptionMeta{}, err
		}
		return s.meta(ctx, saved), nil
	case <-time.After(harvestTimeout):
		return protocol.SubscriptionMeta{}, ErrHarvestTimeout
	case <-ctx.Done():
		return protocol.SubscriptionMeta{}, ErrHarvestCanceled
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
