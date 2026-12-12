package subscription

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/store"
)

// onHarvestResult handles harvested credential bundles returned by a machine from
// either a relayed subscription sign-in (LoginID) or a host import request (RequestID).
// A result is taken only from the machine it was asked of: a sign-in result names a
// pending login on that machine, and the subscription it saves is the one that login was
// started for, never the name or provider the machine reports.
func (s *Service) onHarvestResult(ctx context.Context, machine string, env protocol.Envelope) {
	res, err := protocol.DecodePayload[protocol.CredentialHarvestResult](env)
	if err != nil {
		return
	}
	if res.RequestID != "" {
		s.onRequestedHarvest(ctx, machine, res)
		return
	}
	s.mu.Lock()
	l := s.logins[res.LoginID]
	s.mu.Unlock()
	if res.LoginID == "" || l == nil || l.machine != machine {
		s.logger.Warn("dropping a sign-in harvest no login on this machine asked for", "worker_id", machine, "login_id", res.LoginID)
		return
	}
	s.settleHarvest(l, s.saveSignInHarvest(ctx, l, res))
}

// saveSignInHarvest saves the credential sign-in l's machine shipped as l's subscription,
// and says how that ended.
func (s *Service) saveSignInHarvest(ctx context.Context, l *login, res protocol.CredentialHarvestResult) harvestOutcome {
	switch {
	case res.Error != "":
		s.logger.Warn("subscription sign-in harvest failed", "login_id", res.LoginID, "provider", l.provider, "err", res.Error)
		return harvestOutcome{failure: res.Error}
	case len(res.Found) == 0 || res.Found[0].Bundle == nil:
		s.logger.Warn("subscription sign-in harvest found no credential", "login_id", res.LoginID, "provider", l.provider)
		return harvestOutcome{failure: "the machine found no credential after the sign-in."}
	}
	if _, err := s.SaveHarvested(ctx, l.subscriptionName, l.provider, res.Found[0], 2, HarvestReplace); err != nil {
		s.logger.Warn("save harvested credential failed", "login_id", res.LoginID, "subscription", l.subscriptionName, "err", err)
		return harvestOutcome{failure: err.Error()}
	}
	return harvestOutcome{}
}

// onRequestedHarvest hands a result with a request id to what asked for it: a sign-in
// detection (only from the machine it was asked of), else an import waiting for it.
func (s *Service) onRequestedHarvest(ctx context.Context, machine string, res protocol.CredentialHarvestResult) {
	if a, ok := s.takeAutoHarvest(res.RequestID); ok {
		if a.workerID == machine {
			s.onDetectedSignIn(ctx, a, res)
		}
		return
	}
	s.mu.Lock()
	ch := s.harvestWaiters[res.RequestID]
	delete(s.harvestWaiters, res.RequestID)
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
}

// ErrKept is returned when HarvestReviveExpired leaves a working, disabled or
// cooling-down subscription as it is.
var ErrKept = errors.New("subscription kept as it is")

// HarvestUpsert says what a harvested sign-in does to a subscription of the same name.
type HarvestUpsert int

const (
	// HarvestReplace rotates the bundle and makes the subscription active: a person
	// signed it in, or imported it, by name.
	HarvestReplace HarvestUpsert = iota
	// HarvestReviveExpired rotates the bundle only of an expired subscription: a sign-in
	// a machine merely reported must not undo a person's disable or a usage cooldown.
	HarvestReviveExpired
)

// SaveHarvested keeps a harvested credential as the subscription called name: a new
// one, or the existing one as upsert allows (ErrKept when it does not).
func (s *Service) SaveHarvested(ctx context.Context, name, provider string, c protocol.HarvestedCredential, maxSlots int, upsert HarvestUpsert) (store.Subscription, error) {
	name = strings.TrimSpace(name)
	provider = strings.ToLower(strings.TrimSpace(provider))
	if name == "" {
		name = provider + "-" + time.Now().UTC().Format("20060102-150405")
	}
	if !isValidProvider(provider) {
		return store.Subscription{}, fmt.Errorf("unsupported provider: %s", provider)
	}
	if c.AuthType == "" || !isValidAuthType(c.AuthType) {
		c.AuthType = protocol.SubscriptionAuthOAuthBundle
	}
	if maxSlots <= 0 {
		maxSlots = 2
	}
	// Upsert by name: if a subscription with this name already exists, rotate its bundle
	// and reactivate it. The bundle is sealed for the id of the row it is written to: the
	// existing subscription's, or the new subscription's id assigned here.
	if existing, err := s.st.GetSubscription(ctx, name); err == nil {
		return s.rotateHarvested(ctx, existing, provider, c, upsert)
	}

	id := store.NewSubscriptionID()
	sealed, err := s.SealCredentialBundle(id, c.Bundle)
	if err != nil {
		return store.Subscription{}, err
	}
	created, err := s.st.CreateSubscription(ctx, store.Subscription{
		ID:                 id,
		Name:               name,
		Provider:           provider,
		AuthType:           c.AuthType,
		EncryptedPayload:   sealed,
		ExpiresAt:          c.ExpiresAt,
		RefreshSupported:   c.RefreshSupported,
		Status:             protocol.SubscriptionStatusActive,
		MaxConcurrentSlots: maxSlots,
	})
	if err != nil {
		return store.Subscription{}, err
	}
	s.BroadcastChanged(ctx)
	s.OrderByUse(ctx)
	s.onAdded(ctx)
	return created, nil
}

// rotateHarvested writes a harvested credential onto the existing subscription of its
// name, as upsert allows, and sends the machines running on it the new credentials.
func (s *Service) rotateHarvested(ctx context.Context, existing store.Subscription, provider string, c protocol.HarvestedCredential, upsert HarvestUpsert) (store.Subscription, error) {
	sealed, err := s.SealCredentialBundle(existing.ID, c.Bundle)
	if err != nil {
		return store.Subscription{}, err
	}
	written := false
	updated, err := store.MutateSubscription(ctx, s.st, existing.ID, func(p *store.Subscription) (bool, error) {
		switch upsert {
		case HarvestReplace:
		case HarvestReviveExpired:
			if p.Status != protocol.SubscriptionStatusExpired {
				return false, nil
			}
		}
		written = true
		p.Provider = provider
		p.AuthType = c.AuthType
		p.EncryptedPayload = sealed
		p.ExpiresAt = c.ExpiresAt
		p.RefreshSupported = c.RefreshSupported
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
		return updated, ErrKept
	}
	s.BroadcastChanged(ctx)
	s.PushRefreshed(ctx, updated.ID)
	return updated, nil
}
