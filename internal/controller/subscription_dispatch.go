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

// ErrNoHealthySubscription is returned when an agent's subscriptions are all
// cooling down, expired or disabled, or have no free run slot.
var ErrNoHealthySubscription = errors.New("no healthy subscription available")

const defaultCredentialCooldown = 30 * time.Minute

// errNoSubscription says an agent has no subscription: there is nothing
// else to run it with.
func errNoSubscription(agent string) error {
	return fmt.Errorf("no %s subscription: add one in Subscriptions", providerAgentName(agent))
}

// AcquireSubscriptionLease leases a subscription for a task run: requestedSubscription when
// set, else the agent's least-loaded active one. It takes one of the subscription's run slots
// (held for ownerKey until ReleaseSubscriptionLease) and strips refresh tokens where the hub owns
// refresh.
func (h *Hub) AcquireSubscriptionLease(ctx context.Context, provider, requestedSubscription, ownerKey string) (*protocol.CredentialLease, error) {
	return h.subscriptionLease(ctx, provider, requestedSubscription, ownerKey, true)
}

// chatSubscriptionLease leases a subscription for a chat. A chat is a session, not a run: it
// takes no run slot, so open chats never starve task runs of a subscription.
func (h *Hub) chatSubscriptionLease(ctx context.Context, provider, requestedSubscription string) (*protocol.CredentialLease, error) {
	return h.subscriptionLease(ctx, provider, requestedSubscription, "", false)
}

func (h *Hub) subscriptionLease(ctx context.Context, provider, requestedSubscription, ownerKey string, takeSlot bool) (*protocol.CredentialLease, error) {
	if h == nil || h.store == nil || h.secretBox == nil {
		return nil, errors.New("subscriptions are not available on this hub")
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if _, ok := providers.Get(provider); !ok {
		return nil, fmt.Errorf("agent %q has no subscriptions", provider)
	}
	_, _ = h.store.RecoverExpiredSubscriptionCooldowns(ctx, time.Now().UTC())

	var candidates []store.Subscription
	if req := strings.TrimSpace(requestedSubscription); req != "" {
		p, err := h.store.GetSubscription(ctx, req)
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("there is no subscription %q", req)
		}
		if err != nil {
			return nil, err
		}
		if p.Provider != provider {
			return nil, fmt.Errorf("subscription %q is for %s, not %s", p.Name, providerAgentName(p.Provider), providerAgentName(provider))
		}
		// A subscription the user or the orchestrator chose runs while it cools down (a used-up
		// window is a warning, its run may still fit); only automatic selection skips it.
		usable := p.Status == protocol.SubscriptionStatusActive || p.Status == protocol.SubscriptionStatusCoolingDown
		if !usable || (takeSlot && p.ActiveSlots >= p.MaxConcurrentSlots) {
			return nil, fmt.Errorf("%w: %s is %s", ErrNoHealthySubscription, p.Name, subscriptionUnavailableReason(p, takeSlot))
		}
		candidates = []store.Subscription{p}
	} else {
		all, err := h.store.ListSubscriptions(ctx, store.SubscriptionFilter{Provider: provider})
		if err != nil {
			return nil, err
		}
		if len(all) == 0 {
			return nil, errNoSubscription(provider)
		}
		var cooling []store.Subscription
		for _, p := range all {
			if takeSlot && p.ActiveSlots >= p.MaxConcurrentSlots {
				continue
			}
			switch p.Status {
			case protocol.SubscriptionStatusActive:
				candidates = append(candidates, p)
			case protocol.SubscriptionStatusCoolingDown:
				cooling = append(cooling, p)
			case protocol.SubscriptionStatusExpired, protocol.SubscriptionStatusDisabled:
				// Not leasable until signed in again or resumed.
			}
		}
		if len(candidates) == 0 && len(cooling) > 0 {
			// Every subscription has used up a window: a used-up window is a warning (it may
			// have reset early), so run on the one whose cooldown ends first.
			slices.SortFunc(cooling, func(a, b store.Subscription) int {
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
		// Prefer healthy (not imminently expiring non-refreshable) subscriptions, then least-loaded,
		// then oldest updated_at, then name.
		soonExp := time.Now().UTC().Add(2 * time.Hour)
		expiringSoon := func(p store.Subscription) int {
			if !p.RefreshSupported && p.ExpiresAt != nil && p.ExpiresAt.Before(soonExp) {
				return 1
			}
			return 0
		}
		slices.SortFunc(candidates, func(a, b store.Subscription) int {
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

	var chosen *store.Subscription
	for i := range candidates {
		if !takeSlot {
			chosen = &candidates[i]
			break
		}
		ok, err := h.store.AcquireSubscriptionSlot(ctx, candidates[i].ID)
		if err != nil {
			return nil, err
		}
		if ok {
			chosen = &candidates[i]
			break
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("%w for %s", ErrNoHealthySubscription, providerAgentName(provider))
	}

	lease, err := h.probeLease(*chosen)
	if err != nil {
		if takeSlot {
			_ = h.store.ReleaseSubscriptionSlot(ctx, chosen.ID)
		}
		return nil, err
	}
	if takeSlot {
		if ownerKey != "" {
			h.mu.Lock()
			if h.subscriptionLeases == nil {
				h.subscriptionLeases = map[string]string{}
			}
			h.subscriptionLeases[ownerKey] = chosen.ID
			h.mu.Unlock()
		}
		h.broadcastSubscriptionsChanged(ctx)
	}
	return &lease, nil
}

// subscriptionUnavailableReason says why a subscription can't be leased.
func subscriptionUnavailableReason(p store.Subscription, takeSlot bool) string {
	switch p.Status {
	case protocol.SubscriptionStatusCoolingDown:
		if p.CooldownUntil != nil {
			return "cooling down until " + p.CooldownUntil.Local().Format("Mon 3:04 PM")
		}
		return "cooling down"
	case protocol.SubscriptionStatusExpired:
		return "signed out"
	case protocol.SubscriptionStatusDisabled:
		return "disabled"
	case protocol.SubscriptionStatusActive:
	}
	if takeSlot {
		return fmt.Sprintf("running %d of %d runs at once", p.ActiveSlots, p.MaxConcurrentSlots)
	}
	return string(p.Status)
}

// ReleaseSubscriptionLease releases the active slot held by ownerKey (task ID or "chat:"+chatID).
func (h *Hub) ReleaseSubscriptionLease(ctx context.Context, ownerKey string) {
	if h == nil || h.store == nil || ownerKey == "" {
		return
	}
	h.mu.Lock()
	subscriptionID := h.subscriptionLeases[ownerKey]
	delete(h.subscriptionLeases, ownerKey)
	h.mu.Unlock()
	if subscriptionID == "" {
		return
	}
	_ = h.store.ReleaseSubscriptionSlot(ctx, subscriptionID)
	h.broadcastSubscriptionsChanged(ctx)
}

// HandleSubscriptionRunFailure applies deterministic zero-token failover state transitions
// when a task or chat using a subscription fails with rate_limit, usage_limit, or auth.
// Returns true if another active sibling subscription exists for the same provider.
func (h *Hub) HandleSubscriptionRunFailure(ctx context.Context, ownerKey string, failureCategory protocol.ErrorKind, reason string, resetsAt *time.Time) bool {
	if h == nil || h.store == nil || ownerKey == "" {
		return false
	}
	h.mu.Lock()
	subscriptionID := h.subscriptionLeases[ownerKey]
	delete(h.subscriptionLeases, ownerKey)
	h.mu.Unlock()
	if subscriptionID == "" {
		return false
	}
	defer h.broadcastSubscriptionsChanged(ctx)
	_ = h.store.ReleaseSubscriptionSlot(ctx, subscriptionID)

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
	// edit landing meanwhile is kept (store.MutateSubscription).
	p, err := store.MutateSubscription(ctx, h.store, subscriptionID, func(p *store.Subscription) (bool, error) {
		if failureCategory == protocol.ErrKindAuth {
			p.Status = protocol.SubscriptionStatusExpired
			p.CooldownReason = cmp.Or(strings.TrimSpace(reason), "authentication expired")
		} else {
			until := now.Add(defaultCredentialCooldown)
			if resetsAt != nil && resetsAt.After(now) {
				until = resetsAt.UTC()
			}
			p.Status = protocol.SubscriptionStatusCoolingDown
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

	// Check whether a healthy sibling subscription exists for immediate zero-token requeue
	// (for rate limits, usage limits, AND auth failures alike).
	siblings, err := h.store.ListSubscriptions(ctx, store.SubscriptionFilter{
		Provider: p.Provider,
		Status:   protocol.SubscriptionStatusActive,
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
				h.broadcastSubscriptionsChanged(ctx)
				h.kickScheduler()
			},
			OnSubscriptionRefreshed: func(ctx context.Context, subscriptionID string) {
				h.pushRefreshedCredential(ctx, subscriptionID)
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

// pushRefreshedCredential sends subscriptionID's freshly stripped lease to the machines
// running a task or an open chat on it, so those sessions rewrite their materialized
// auth files in place (credential.refresh). No other machine gets it: a machine that
// isn't running on the subscription gets its credentials with its next lease.
func (h *Hub) pushRefreshedCredential(ctx context.Context, subscriptionID string) {
	if h == nil || h.store == nil || h.secretBox == nil || strings.TrimSpace(subscriptionID) == "" {
		return
	}
	p, err := h.store.GetSubscription(ctx, subscriptionID)
	if err != nil || p.Status == protocol.SubscriptionStatusDisabled {
		return
	}
	holders := h.credentialHolders(ctx, p)
	if len(holders) == 0 {
		return
	}
	lease, err := h.probeLease(p)
	if err != nil || len(lease.Files) == 0 {
		return
	}
	payload := protocol.CredentialRefresh{Lease: lease}
	for _, wc := range holders {
		h.sendWorkerJSON(wc, protocol.MsgCredentialRefresh, payload)
	}
}

// credentialHolders lists the connected machines running on subscription p: those running a
// task that leased it, and those whose last heartbeat lists an open chat on it (a chat
// with no account chosen runs on its agent's subscriptions, so it counts for each).
func (h *Hub) credentialHolders(ctx context.Context, p store.Subscription) []*workerConn {
	var taskIDs []string
	open := map[string][]string{} // worker id -> open chat ids
	h.mu.RLock()
	for owner, id := range h.subscriptionLeases {
		if taskID, ok := strings.CutPrefix(owner, "task:"); ok && id == p.ID {
			taskIDs = append(taskIDs, taskID)
		}
	}
	for workerID, m := range h.workerMetrics {
		if m != nil && len(m.OpenChats) > 0 {
			open[workerID] = slices.Clone(m.OpenChats)
		}
	}
	h.mu.RUnlock()

	holding := map[string]bool{}
	for _, id := range taskIDs {
		if t, err := h.store.GetTask(ctx, id); err == nil && t.WorkerID != "" {
			holding[t.WorkerID] = true
		}
	}
	for workerID, chatIDs := range open {
		for _, id := range chatIDs {
			cs, err := h.store.GetChatSession(ctx, id)
			if err != nil || cs.WorkerID != workerID {
				continue
			}
			if cs.AccountID == p.ID || (cs.AccountID == "" && strings.EqualFold(cs.Agent, p.Provider)) {
				holding[workerID] = true
				break
			}
		}
	}
	out := make([]*workerConn, 0, len(holding))
	for workerID := range holding {
		if wc := h.workerConnFor(workerID); wc != nil {
			out = append(out, wc)
		}
	}
	return out
}

// applyCredentialDirective mirrors a provider.disable directive onto a matching
// subscription so set_policy(target="claude-personal", directive="provider.disable", ...)
// immediately pauses or cools down that subscription, and re-enables it when ended.
func (h *Hub) applyCredentialDirective(ctx context.Context, d store.Directive, ended bool) {
	if h == nil || h.store == nil || d.Kind != store.DirectiveProviderDisable {
		return
	}
	now := time.Now().UTC()
	_, err := store.MutateSubscription(ctx, h.store, strings.TrimSpace(d.Target), func(p *store.Subscription) (bool, error) {
		if ended {
			if p.Status == protocol.SubscriptionStatusDisabled || p.Status == protocol.SubscriptionStatusCoolingDown {
				p.Status = protocol.SubscriptionStatusActive
				p.CooldownUntil = nil
				p.CooldownReason = ""
			}
		} else {
			if d.Until != nil && d.Until.After(now) {
				u := d.Until.UTC()
				p.Status = protocol.SubscriptionStatusCoolingDown
				p.CooldownUntil = &u
			} else {
				p.Status = protocol.SubscriptionStatusDisabled
				p.CooldownUntil = nil
			}
			p.CooldownReason = cmp.Or(strings.TrimSpace(d.Reason), "disabled by policy")
		}
		p.UpdatedAt = now
		return true, nil
	})
	if err == nil {
		h.broadcastSubscriptionsChanged(ctx)
	}
}
