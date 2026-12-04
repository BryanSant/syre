package controller

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// ErrNoHealthyCredentialProfile is returned when vaulted profiles exist for a provider
// but none are currently active with an available concurrency slot.
var ErrNoHealthyCredentialProfile = errors.New("no healthy credential profile available for provider")

const defaultCredentialCooldown = 30 * time.Minute

// AcquireVaultLease selects an active vaulted CredentialProfile for provider (either
// requestedProfile if non-empty, or the least-loaded active profile), atomically acquires
// a slot, strips refresh tokens where the hub owns refresh, and returns a CredentialLease.
//
// If no vaulted profiles exist for provider at all, returns (nil, nil).
func (h *Hub) AcquireVaultLease(ctx context.Context, provider, requestedProfile, ownerKey string) (*protocol.CredentialLease, error) {
	if h == nil || h.store == nil || h.secretBox == nil {
		return nil, nil
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if !isValidVaultProvider(provider) {
		return nil, nil
	}
	_, _ = h.store.RecoverExpiredCredentialCooldowns(ctx, time.Now().UTC())

	allForProvider, err := h.store.ListCredentialProfiles(ctx, store.CredentialProfileFilter{Provider: provider})
	if err != nil {
		return nil, err
	}
	if len(allForProvider) == 0 && strings.TrimSpace(requestedProfile) == "" {
		return nil, nil
	}

	var candidates []store.CredentialProfile
	if req := strings.TrimSpace(requestedProfile); req != "" {
		p, err := h.store.GetCredentialProfile(ctx, req)
		if err != nil {
			// requestedProfile is the run's account id, which names either a vault profile
			// or one of the machine's own accounts. With no vault profiles for the provider
			// it is the latter: the worker resolves it and fails the run if it has no such
			// account.
			if len(allForProvider) == 0 {
				return nil, nil
			}
			return nil, err
		}
		if p.Status != store.CredStatusActive || p.ActiveSlots >= p.MaxConcurrentSlots {
			return nil, ErrNoHealthyCredentialProfile
		}
		candidates = []store.CredentialProfile{p}
	} else {
		for _, p := range allForProvider {
			if p.Status == store.CredStatusActive && p.ActiveSlots < p.MaxConcurrentSlots {
				candidates = append(candidates, p)
			}
		}
		// Least-loaded first, then oldest updated_at, then name.
		slices.SortFunc(candidates, func(a, b store.CredentialProfile) int {
			if c := cmp.Compare(a.ActiveSlots, b.ActiveSlots); c != 0 {
				return c
			}
			if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
				return c
			}
			return cmp.Compare(a.Name, b.Name)
		})
	}

	var chosen *store.CredentialProfile
	for i := range candidates {
		ok, err := h.store.AcquireCredentialSlot(ctx, candidates[i].ID)
		if err != nil {
			return nil, err
		}
		if ok {
			chosen = &candidates[i]
			break
		}
	}
	if chosen == nil {
		return nil, ErrNoHealthyCredentialProfile
	}

	bundle, err := h.OpenCredentialBundle(*chosen)
	if err != nil {
		_ = h.store.ReleaseCredentialSlot(ctx, chosen.ID)
		return nil, err
	}
	if prov, ok := providers.Get(chosen.Provider); ok && chosen.RefreshSupported {
		bundle = prov.StripForLease(bundle)
	}

	if ownerKey != "" {
		h.mu.Lock()
		if h.vaultLeases == nil {
			h.vaultLeases = map[string]string{}
		}
		h.vaultLeases[ownerKey] = chosen.ID
		h.mu.Unlock()
	}
	h.broadcastCredentialsChanged(ctx)

	return &protocol.CredentialLease{
		ProfileID:   chosen.ID,
		ProfileName: chosen.Name,
		Provider:    chosen.Provider,
		Files:       bundle.Files,
		EnvVars:     bundle.EnvVars,
	}, nil
}

// ReleaseVaultLease releases the active slot held by ownerKey (task ID or "chat:"+chatID).
func (h *Hub) ReleaseVaultLease(ctx context.Context, ownerKey string) {
	if h == nil || h.store == nil || ownerKey == "" {
		return
	}
	h.mu.Lock()
	profileID := h.vaultLeases[ownerKey]
	delete(h.vaultLeases, ownerKey)
	h.mu.Unlock()
	if profileID == "" {
		return
	}
	_ = h.store.ReleaseCredentialSlot(ctx, profileID)
	h.broadcastCredentialsChanged(ctx)
}

// HandleVaultRunFailure applies deterministic zero-token failover state transitions
// when a task or chat using a vaulted profile fails with rate_limit, usage_limit, or auth.
// Returns true if another active sibling profile exists for the same provider.
func (h *Hub) HandleVaultRunFailure(ctx context.Context, ownerKey, failureCategory, reason string, resetsAt *time.Time) bool {
	if h == nil || h.store == nil || ownerKey == "" {
		return false
	}
	h.mu.Lock()
	profileID := h.vaultLeases[ownerKey]
	delete(h.vaultLeases, ownerKey)
	h.mu.Unlock()
	if profileID == "" {
		return false
	}
	defer h.broadcastCredentialsChanged(ctx)
	_ = h.store.ReleaseCredentialSlot(ctx, profileID)

	p, err := h.store.GetCredentialProfile(ctx, profileID)
	if err != nil {
		return false
	}

	now := time.Now().UTC()
	switch failureCategory {
	case protocol.ErrKindUsageLimit, protocol.ErrKindRateLimit:
		until := now.Add(defaultCredentialCooldown)
		if resetsAt != nil && resetsAt.After(now) {
			until = resetsAt.UTC()
		}
		p.Status = store.CredStatusCoolingDown
		p.CooldownUntil = &until
		p.CooldownReason = cmp.Or(strings.TrimSpace(reason), failureCategory)
		p.UpdatedAt = now
		_ = h.store.UpdateCredentialProfile(ctx, p)
	case protocol.ErrKindAuth:
		p.Status = store.CredStatusExpired
		p.CooldownReason = cmp.Or(strings.TrimSpace(reason), "authentication expired")
		p.UpdatedAt = now
		_ = h.store.UpdateCredentialProfile(ctx, p)
		return false
	default:
		return false
	}

	// Check whether a healthy sibling profile exists for immediate zero-token requeue.
	siblings, err := h.store.ListCredentialProfiles(ctx, store.CredentialProfileFilter{
		Provider: p.Provider,
		Status:   store.CredStatusActive,
	})
	if err != nil {
		return false
	}
	for _, s := range siblings {
		if s.ID != p.ID && s.ActiveSlots < s.MaxConcurrentSlots {
			return true
		}
	}
	return false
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
				h.broadcastCredentialsChanged(ctx)
				h.kickScheduler()
			},
		})
		h.goBackground(func(ctx context.Context) {
			ref.Run(ctx)
		})
	})
}

// applyCredentialDirective mirrors a provider.disable directive onto a matching vaulted
// CredentialProfile so set_policy(target="claude-personal", directive="provider.disable", ...)
// immediately pauses or cools down that profile, and re-enables it when ended.
func (h *Hub) applyCredentialDirective(ctx context.Context, d store.Directive, ended bool) {
	if h == nil || h.store == nil || d.Kind != store.DirectiveProviderDisable {
		return
	}
	p, err := h.store.GetCredentialProfile(ctx, strings.TrimSpace(d.Target))
	if err != nil {
		return
	}
	now := time.Now().UTC()
	if ended {
		if p.Status == store.CredStatusDisabled || p.Status == store.CredStatusCoolingDown {
			p.Status = store.CredStatusActive
			p.CooldownUntil = nil
			p.CooldownReason = ""
		}
	} else {
		if d.Until != nil && d.Until.After(now) {
			u := d.Until.UTC()
			p.Status = store.CredStatusCoolingDown
			p.CooldownUntil = &u
		} else {
			p.Status = store.CredStatusDisabled
			p.CooldownUntil = nil
		}
		p.CooldownReason = cmp.Or(strings.TrimSpace(d.Reason), "disabled by policy")
	}
	p.UpdatedAt = now
	if err := h.store.UpdateCredentialProfile(ctx, p); err == nil {
		h.broadcastCredentialsChanged(ctx)
	}
}
