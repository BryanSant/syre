package subscription

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// ErrNoHealthy is returned when an agent's subscriptions are all cooling down, expired
// or disabled, or have no free run slot.
var ErrNoHealthy = errors.New("no healthy subscription available")

const defaultCredentialCooldown = 30 * time.Minute

// errNoSubscription says an agent has no subscription: there is nothing else to run it
// with.
func errNoSubscription(agent string) error {
	return fmt.Errorf("no %s subscription: add one in Agents", AgentName(agent))
}

// AcquireLease leases a subscription for a task run: requested when set, else the
// agent's least-loaded active one. It takes one of the subscription's run slots (held
// for ownerKey until ReleaseLease) and strips refresh tokens where the hub owns refresh.
func (s *Service) AcquireLease(ctx context.Context, provider, requested, ownerKey string) (*protocol.CredentialLease, error) {
	return s.lease(ctx, provider, requested, ownerKey, true)
}

// ChatLease leases a subscription for a chat. A chat is a session, not a run: it takes
// no run slot, so open chats never starve task runs of a subscription.
func (s *Service) ChatLease(ctx context.Context, provider, requested string) (*protocol.CredentialLease, error) {
	return s.lease(ctx, provider, requested, "", false)
}

// lease picks the subscription (leaseCandidates), takes a run slot of the first that
// has one free when takeSlot (else takes the first), and returns its lease; with a slot
// taken, ownerKey holds it.
func (s *Service) lease(ctx context.Context, provider, requested, ownerKey string, takeSlot bool) (*protocol.CredentialLease, error) {
	if s == nil || s.st == nil || s.secretBox() == nil {
		return nil, errors.New("subscriptions are not available on this hub")
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if _, ok := providers.Get(provider); !ok {
		return nil, fmt.Errorf("agent %q has no subscriptions", provider)
	}
	_, _ = s.st.RecoverExpiredSubscriptionCooldowns(ctx, time.Now().UTC())

	candidates, err := s.leaseCandidates(ctx, provider, requested, takeSlot)
	if err != nil {
		return nil, err
	}
	var chosen *store.Subscription
	for i := range candidates {
		if !takeSlot {
			chosen = &candidates[i]
			break
		}
		ok, err := s.st.AcquireSubscriptionSlot(ctx, candidates[i].ID)
		if err != nil {
			return nil, err
		}
		if ok {
			chosen = &candidates[i]
			break
		}
	}
	if chosen == nil {
		return nil, fmt.Errorf("%w for %s", ErrNoHealthy, AgentName(provider))
	}

	lease, err := s.probeLease(*chosen)
	if err != nil {
		if takeSlot {
			_ = s.st.ReleaseSubscriptionSlot(ctx, chosen.ID)
		}
		return nil, err
	}
	if takeSlot {
		if ownerKey != "" {
			s.mu.Lock()
			s.leases[ownerKey] = chosen.ID
			s.mu.Unlock()
		}
		s.BroadcastChanged(ctx)
	}
	return &lease, nil
}

// leaseCandidates is the subscriptions a lease may take, in order: the requested one
// (an error says why it can't run), else pickCandidates.
func (s *Service) leaseCandidates(ctx context.Context, provider, requested string, takeSlot bool) ([]store.Subscription, error) {
	req := strings.TrimSpace(requested)
	if req == "" {
		return s.pickCandidates(ctx, provider, takeSlot)
	}
	p, err := s.st.GetSubscription(ctx, req)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("there is no subscription %q", req)
	}
	if err != nil {
		return nil, err
	}
	if p.Provider != provider {
		return nil, fmt.Errorf("subscription %q is for %s, not %s", p.Name, AgentName(p.Provider), AgentName(provider))
	}
	// A subscription the user or the orchestrator chose runs while it cools down (a used-up
	// window is a warning, its run may still fit); only automatic selection skips it.
	usable := p.Status == protocol.SubscriptionStatusActive || p.Status == protocol.SubscriptionStatusCoolingDown
	if !usable || (takeSlot && p.ActiveSlots >= p.MaxConcurrentSlots) {
		return nil, fmt.Errorf("%w: %s is %s", ErrNoHealthy, p.Name, unavailableReason(p, takeSlot))
	}
	return []store.Subscription{p}, nil
}

// pickCandidates is the agent's subscriptions an automatic lease may take: the active
// ones with a free slot (when takeSlot), else the cooling-down one whose cooldown ends
// first; healthy (not imminently expiring non-refreshable) first, then in the person's
// order (Position): work moves to the next subscription only when the one before it
// cannot take it.
func (s *Service) pickCandidates(ctx context.Context, provider string, takeSlot bool) ([]store.Subscription, error) {
	all, err := s.st.ListSubscriptions(ctx, store.SubscriptionFilter{Provider: provider})
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, errNoSubscription(provider)
	}
	var candidates, cooling []store.Subscription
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
		return cmp.Or(cmp.Compare(a.Position, b.Position), cmp.Compare(a.Name, b.Name))
	})
	return candidates, nil
}

// unavailableReason says why a subscription can't be leased.
func unavailableReason(p store.Subscription, takeSlot bool) string {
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

// takeLease removes and returns the subscription ownerKey holds a slot of.
func (s *Service) takeLease(ownerKey string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.leases[ownerKey]
	delete(s.leases, ownerKey)
	return id
}

// ReleaseLease releases the active slot held by ownerKey (task ID or "chat:"+chatID).
func (s *Service) ReleaseLease(ctx context.Context, ownerKey string) {
	if s == nil || s.st == nil || ownerKey == "" {
		return
	}
	subscriptionID := s.takeLease(ownerKey)
	if subscriptionID == "" {
		return
	}
	_ = s.st.ReleaseSubscriptionSlot(ctx, subscriptionID)
	s.BroadcastChanged(ctx)
}

// HandleRunFailure applies deterministic zero-token failover state transitions when a
// task or chat using a subscription fails with rate_limit, usage_limit, or auth. It
// reports whether another active sibling subscription exists for the same provider.
func (s *Service) HandleRunFailure(ctx context.Context, ownerKey string, failureCategory protocol.ErrorKind, reason string, resetsAt *time.Time) bool {
	if s == nil || s.st == nil || ownerKey == "" {
		return false
	}
	subscriptionID := s.takeLease(ownerKey)
	if subscriptionID == "" {
		return false
	}
	defer s.BroadcastChanged(ctx)
	_ = s.st.ReleaseSubscriptionSlot(ctx, subscriptionID)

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
	p, err := store.MutateSubscription(ctx, s.st, subscriptionID, func(p *store.Subscription) (bool, error) {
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
		s.push.CredentialExpired(p.ID, p.Provider, p.Name, p.CooldownReason)
	}

	// Check whether a healthy sibling subscription exists for immediate zero-token requeue
	// (for rate limits, usage limits, AND auth failures alike).
	siblings, err := s.st.ListSubscriptions(ctx, store.SubscriptionFilter{
		Provider: p.Provider,
		Status:   protocol.SubscriptionStatusActive,
	})
	if err != nil {
		return false
	}
	for _, sib := range siblings {
		if sib.ID != p.ID && sib.ActiveSlots < sib.MaxConcurrentSlots {
			return true
		}
	}
	return false
}

// MarkUsedUp records that subscription id's usage window is used up, as a chat's turn
// on it found: it cools down until resetsAt (30 minutes when the agent gave no time), so
// new work moves to the next subscription at once instead of waiting for a keeper's next
// reading. False when there is no such subscription or it is not in use (off, signed out).
func (s *Service) MarkUsedUp(ctx context.Context, id, reason string, resetsAt *time.Time) bool {
	if s == nil || s.st == nil || id == "" {
		return false
	}
	now := time.Now().UTC()
	marked := false
	_, err := store.MutateSubscription(ctx, s.st, id, func(p *store.Subscription) (bool, error) {
		switch p.Status {
		case protocol.SubscriptionStatusActive, protocol.SubscriptionStatusCoolingDown:
		case protocol.SubscriptionStatusExpired, protocol.SubscriptionStatusDisabled:
			return false, nil
		}
		until := now.Add(defaultCredentialCooldown)
		if resetsAt != nil && resetsAt.After(now) {
			until = resetsAt.UTC()
		}
		p.Status = protocol.SubscriptionStatusCoolingDown
		p.CooldownUntil = &until
		p.CooldownReason = cmp.Or(strings.TrimSpace(reason), string(protocol.ErrKindUsageLimit))
		p.UpdatedAt = now
		marked = true
		return true, nil
	})
	if err != nil || !marked {
		return false
	}
	s.BroadcastChanged(ctx)
	return true
}

// PushRefreshed sends subscriptionID's freshly stripped lease to the machines running a
// task or an open chat on it, so those sessions rewrite their materialized auth files in
// place (credential.refresh). No other machine gets it: a machine that isn't running on
// the subscription gets its credentials with its next lease.
func (s *Service) PushRefreshed(ctx context.Context, subscriptionID string) {
	if s == nil || s.st == nil || s.secretBox() == nil || strings.TrimSpace(subscriptionID) == "" {
		return
	}
	p, err := s.st.GetSubscription(ctx, subscriptionID)
	if err != nil || p.Status == protocol.SubscriptionStatusDisabled {
		return
	}
	holders := s.credentialHolders(ctx, p)
	if len(holders) == 0 {
		return
	}
	lease, err := s.probeLease(p)
	if err != nil || len(lease.Files) == 0 {
		return
	}
	payload := protocol.CredentialRefresh{Lease: lease}
	for _, machine := range holders {
		_ = s.links.Send(machine, protocol.MsgCredentialRefresh, payload) // a machine that left gets its credentials with its next lease
	}
}

// credentialHolders lists the connected machines running on subscription p: those
// running a task that leased it, and those whose last heartbeat lists an open chat on it
// (a chat with no account chosen runs on its agent's subscriptions, so it counts for
// each).
func (s *Service) credentialHolders(ctx context.Context, p store.Subscription) []string {
	var taskIDs []string
	s.mu.Lock()
	for owner, id := range s.leases {
		if taskID, ok := strings.CutPrefix(owner, "task:"); ok && id == p.ID {
			taskIDs = append(taskIDs, taskID)
		}
	}
	s.mu.Unlock()
	open := s.machines.OpenChats()

	holding := map[string]bool{}
	for _, id := range taskIDs {
		if t, err := s.st.GetTask(ctx, id); err == nil && t.WorkerID != "" {
			holding[t.WorkerID] = true
		}
	}
	for workerID, chatIDs := range open {
		for _, id := range chatIDs {
			cs, err := s.st.GetChatSession(ctx, id)
			if err != nil || cs.WorkerID != workerID {
				continue
			}
			if cs.AccountID == p.ID || (cs.AccountID == "" && strings.EqualFold(cs.Agent, p.Provider)) {
				holding[workerID] = true
				break
			}
		}
	}
	out := make([]string, 0, len(holding))
	for workerID := range holding {
		if s.links.Linked(workerID) {
			out = append(out, workerID)
		}
	}
	return out
}

// ApplyCredentialDirective mirrors a provider.disable directive onto a matching
// subscription so set_policy(target="claude-personal", directive="provider.disable", ...)
// immediately pauses or cools down that subscription, and re-enables it when ended.
func (s *Service) ApplyCredentialDirective(ctx context.Context, d store.Directive, ended bool) {
	if s == nil || s.st == nil || d.Kind != store.DirectiveProviderDisable {
		return
	}
	now := time.Now().UTC()
	_, err := store.MutateSubscription(ctx, s.st, strings.TrimSpace(d.Target), func(p *store.Subscription) (bool, error) {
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
		s.BroadcastChanged(ctx)
	}
}
