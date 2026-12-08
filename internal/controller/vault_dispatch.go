package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/auth"
	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// ErrNoHealthyCredentialProfile is returned when an agent's subscriptions are all
// cooling down, expired or disabled, or have no free run slot.
var ErrNoHealthyCredentialProfile = errors.New("no healthy subscription available")

const defaultCredentialCooldown = 30 * time.Minute

// errNoSubscription says an agent has no subscription in the vault: there is nothing
// else to run it with.
func errNoSubscription(agent string) error {
	return fmt.Errorf("no %s subscription in the credential vault: add one in Settings → Credential Vault", providerAgentName(agent))
}

// AcquireVaultLease leases a vaulted subscription for a task run: requestedProfile when
// set, else the agent's least-loaded active one. It takes one of the profile's run slots
// (held for ownerKey until ReleaseVaultLease) and strips refresh tokens where the hub owns
// refresh.
func (h *Hub) AcquireVaultLease(ctx context.Context, provider, requestedProfile, ownerKey string) (*protocol.CredentialLease, error) {
	return h.vaultLease(ctx, provider, requestedProfile, ownerKey, true)
}

// chatVaultLease leases a subscription for a chat. A chat is a session, not a run: it
// takes no run slot, so open chats never starve task runs of a subscription.
func (h *Hub) chatVaultLease(ctx context.Context, provider, requestedProfile string) (*protocol.CredentialLease, error) {
	return h.vaultLease(ctx, provider, requestedProfile, "", false)
}

func (h *Hub) vaultLease(ctx context.Context, provider, requestedProfile, ownerKey string, takeSlot bool) (*protocol.CredentialLease, error) {
	if h == nil || h.store == nil || h.secretBox == nil {
		return nil, errors.New("the credential vault is not available on this hub")
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if _, ok := providers.Get(provider); !ok {
		return nil, fmt.Errorf("agent %q has no subscriptions", provider)
	}
	_, _ = h.store.RecoverExpiredCredentialCooldowns(ctx, time.Now().UTC())

	var candidates []store.CredentialProfile
	if req := strings.TrimSpace(requestedProfile); req != "" {
		p, err := h.store.GetCredentialProfile(ctx, req)
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("subscription %q is not in the credential vault", req)
		}
		if err != nil {
			return nil, err
		}
		if p.Provider != provider {
			return nil, fmt.Errorf("subscription %q is for %s, not %s", p.Name, providerAgentName(p.Provider), providerAgentName(provider))
		}
		// A subscription the user or the orchestrator chose runs while it cools down (a used-up
		// window is a warning, its run may still fit); only automatic selection skips it.
		usable := p.Status == store.CredStatusActive || p.Status == store.CredStatusCoolingDown
		if !usable || (takeSlot && p.ActiveSlots >= p.MaxConcurrentSlots) {
			return nil, fmt.Errorf("%w: %s is %s", ErrNoHealthyCredentialProfile, p.Name, profileUnavailableReason(p, takeSlot))
		}
		candidates = []store.CredentialProfile{p}
	} else {
		all, err := h.store.ListCredentialProfiles(ctx, store.CredentialProfileFilter{Provider: provider})
		if err != nil {
			return nil, err
		}
		if len(all) == 0 {
			return nil, errNoSubscription(provider)
		}
		var cooling []store.CredentialProfile
		for _, p := range all {
			if takeSlot && p.ActiveSlots >= p.MaxConcurrentSlots {
				continue
			}
			switch p.Status {
			case store.CredStatusActive:
				candidates = append(candidates, p)
			case store.CredStatusCoolingDown:
				cooling = append(cooling, p)
			}
		}
		if len(candidates) == 0 && len(cooling) > 0 {
			// Every subscription has used up a window: a used-up window is a warning (it may
			// have reset early), so run on the one whose cooldown ends first.
			slices.SortFunc(cooling, func(a, b store.CredentialProfile) int {
				switch {
				case a.CooldownUntil == nil && b.CooldownUntil == nil:
					return 0
				case a.CooldownUntil == nil:
					return 1
				case b.CooldownUntil == nil:
					return -1
				}
				return a.CooldownUntil.Compare(*b.CooldownUntil)
			})
			candidates = cooling[:1]
		}
		// Prefer healthy (not imminently expiring non-refreshable) profiles, then least-loaded,
		// then oldest updated_at, then name.
		soonExp := time.Now().UTC().Add(2 * time.Hour)
		expiringSoon := func(p store.CredentialProfile) int {
			if !p.RefreshSupported && p.ExpiresAt != nil && p.ExpiresAt.Before(soonExp) {
				return 1
			}
			return 0
		}
		slices.SortFunc(candidates, func(a, b store.CredentialProfile) int {
			if c := cmp.Compare(expiringSoon(a), expiringSoon(b)); c != 0 {
				return c
			}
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
		if !takeSlot {
			chosen = &candidates[i]
			break
		}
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
		return nil, fmt.Errorf("%w for %s", ErrNoHealthyCredentialProfile, providerAgentName(provider))
	}

	// Preemptively refresh an OAuth token that is close to expiring before handing out a
	// fresh lease so newly launched runs start with a full token lifetime.
	if chosen.RefreshSupported && chosen.ExpiresAt != nil && chosen.ExpiresAt.Before(time.Now().UTC().Add(30*time.Minute)) {
		h.mu.RLock()
		ref := h.credRefresher
		h.mu.RUnlock()
		if ref != nil {
			if updated, rerr := ref.RefreshProfile(ctx, chosen.ID); rerr == nil && updated {
				if reloaded, gerr := h.store.GetCredentialProfile(ctx, chosen.ID); gerr == nil {
					chosen = &reloaded
				}
			}
		}
	}

	lease, err := h.probeLease(*chosen)
	if err != nil {
		if takeSlot {
			_ = h.store.ReleaseCredentialSlot(ctx, chosen.ID)
		}
		return nil, err
	}
	if takeSlot {
		if ownerKey != "" {
			h.mu.Lock()
			if h.vaultLeases == nil {
				h.vaultLeases = map[string]string{}
			}
			h.vaultLeases[ownerKey] = chosen.ID
			h.mu.Unlock()
		}
		h.broadcastCredentialsChanged(ctx)
	}
	return &lease, nil
}

// profileUnavailableReason says why a profile can't be leased.
func profileUnavailableReason(p store.CredentialProfile, takeSlot bool) string {
	switch p.Status {
	case store.CredStatusCoolingDown:
		if p.CooldownUntil != nil {
			return "cooling down until " + p.CooldownUntil.Local().Format("Mon 3:04 PM")
		}
		return "cooling down"
	case store.CredStatusExpired:
		return "signed out"
	case store.CredStatusDisabled:
		return "disabled"
	}
	if takeSlot {
		return fmt.Sprintf("running %d of %d runs at once", p.ActiveSlots, p.MaxConcurrentSlots)
	}
	return p.Status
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
func (h *Hub) HandleVaultRunFailure(ctx context.Context, ownerKey string, failureCategory protocol.ErrorKind, reason string, resetsAt *time.Time) bool {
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

	now := time.Now().UTC()
	switch failureCategory {
	case protocol.ErrKindUsageLimit, protocol.ErrKindRateLimit, protocol.ErrKindAuth:
	case protocol.ErrKindExit, protocol.ErrKindNotFound, protocol.ErrKindModel, protocol.ErrKindTimeout,
		protocol.ErrKindProtocol, protocol.ErrKindOther, protocol.ErrKindOOM, protocol.ErrKindDiskFull,
		protocol.ErrKindMissingTool, protocol.ErrKindVerify, protocol.ErrKindAgentError,
		protocol.ErrKindCanceled, protocol.ErrKindLost, protocol.ErrKindConflict, protocol.ErrKindStalled,
		protocol.ErrKindMemoryPressureShed, protocol.ErrKindMigration, protocol.ErrKindPrepare, protocol.FailureHostMemoryFull, "":
		return false
	}
	// Only the status columns change, on the row as it is when written: a refresh or an
	// edit landing meanwhile is kept (store.MutateCredentialProfile).
	p, err := store.MutateCredentialProfile(ctx, h.store, profileID, func(p *store.CredentialProfile) (bool, error) {
		if failureCategory == protocol.ErrKindAuth {
			p.Status = store.CredStatusExpired
			p.CooldownReason = cmp.Or(strings.TrimSpace(reason), "authentication expired")
		} else {
			until := now.Add(defaultCredentialCooldown)
			if resetsAt != nil && resetsAt.After(now) {
				until = resetsAt.UTC()
			}
			p.Status = store.CredStatusCoolingDown
			p.CooldownUntil = &until
			p.CooldownReason = cmp.Or(strings.TrimSpace(reason), string(failureCategory))
		}
		p.UpdatedAt = now
		return true, nil
	})
	if err != nil {
		return false
	}
	if failureCategory == protocol.ErrKindAuth {
		h.pushCredentialExpired(p.ID, p.Provider, p.Name, p.CooldownReason)
	}

	// Check whether a healthy sibling profile exists for immediate zero-token requeue
	// (for rate limits, usage limits, AND auth failures alike).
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
			OnProfileRefreshed: func(ctx context.Context, profileID string) {
				h.pushRefreshedCredential(ctx, profileID)
			},
			OnProfileExpired: func(_ context.Context, profileID, provider, name, reason string) {
				h.pushCredentialExpired(profileID, provider, name, reason)
			},
			OnProfileExpiring: func(_ context.Context, profileID, provider, name string, expiresAt time.Time) {
				h.pushCredentialExpiring(profileID, provider, name, expiresAt)
			},
		})
		h.mu.Lock()
		h.credRefresher = ref
		h.mu.Unlock()
		h.goBackground(func(ctx context.Context) {
			ref.Run(ctx)
		})
	})
}

// pushRefreshedCredential sends a freshly stripped CredentialLease for profileID to every
// connected worker so running chats and tasks using that subscription atomically rewrite
// their materialized auth files in place.
func (h *Hub) pushRefreshedCredential(ctx context.Context, profileID string) {
	if h == nil || h.store == nil || h.secretBox == nil || strings.TrimSpace(profileID) == "" {
		return
	}
	p, err := h.store.GetCredentialProfile(ctx, profileID)
	if err != nil || p.Status == store.CredStatusDisabled {
		return
	}
	lease, err := h.probeLease(p)
	if err != nil || len(lease.Files) == 0 {
		return
	}
	h.mu.RLock()
	workers := make([]*workerConn, 0, len(h.workers))
	for _, wc := range h.workers {
		workers = append(workers, wc)
	}
	h.mu.RUnlock()
	payload := protocol.CredentialRefresh{Lease: lease}
	for _, wc := range workers {
		h.sendWorkerJSON(wc, protocol.MsgCredentialRefresh, payload)
	}
}

// applyCredentialDirective mirrors a provider.disable directive onto a matching vaulted
// CredentialProfile so set_policy(target="claude-personal", directive="provider.disable", ...)
// immediately pauses or cools down that profile, and re-enables it when ended.
func (h *Hub) applyCredentialDirective(ctx context.Context, d store.Directive, ended bool) {
	if h == nil || h.store == nil || d.Kind != store.DirectiveProviderDisable {
		return
	}
	now := time.Now().UTC()
	_, err := store.MutateCredentialProfile(ctx, h.store, strings.TrimSpace(d.Target), func(p *store.CredentialProfile) (bool, error) {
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
		return true, nil
	})
	if err == nil {
		h.broadcastCredentialsChanged(ctx)
	}
}
