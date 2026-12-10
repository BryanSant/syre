package subscription

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/auth/providers"
	"github.com/BryanSant/syre/internal/protocol"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/store"
)

// isValidProvider reports whether a person can add a subscription for agent CLI p.
func isValidProvider(p string) bool {
	return providers.TakesSecret(p)
}

// isValidAuthType reports whether t is a subscription auth type.
func isValidAuthType(t protocol.SubscriptionAuthType) bool {
	switch t {
	case protocol.SubscriptionAuthOAuthBundle, protocol.SubscriptionAuthLongLivedToken, protocol.SubscriptionAuthAPIKey:
		return true
	default:
		return false
	}
}

// isValidStatus reports whether st is a subscription status.
func isValidStatus(st protocol.SubscriptionStatus) bool {
	switch st {
	case protocol.SubscriptionStatusActive, protocol.SubscriptionStatusCoolingDown, protocol.SubscriptionStatusExpired, protocol.SubscriptionStatusDisabled:
		return true
	default:
		return false
	}
}

// ExpiryWarning is how long before a sign-in that cannot be refreshed ends that the
// subscription says so (SubscriptionMeta.ExpiresSoon).
const ExpiryWarning = 30 * 24 * time.Hour

// expiresSoon reports whether p's sign-in, which nothing refreshes, ends within
// ExpiryWarning of now (or already has).
func expiresSoon(p store.Subscription, now time.Time) bool {
	return !p.RefreshSupported && p.ExpiresAt != nil && p.ExpiresAt.Sub(now) < ExpiryWarning
}

// toMeta is a subscription as browsers see it: everything but its sealed bundle.
func toMeta(p store.Subscription) protocol.SubscriptionMeta {
	return protocol.SubscriptionMeta{
		Billing:            p.AuthType.Billing(),
		ExpiresSoon:        expiresSoon(p, time.Now()),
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
		Position:           p.Position,
		DefaultModel:       p.DefaultModel,
		DefaultEffort:      p.DefaultEffort,
		CreatedAt:          p.CreatedAt,
		UpdatedAt:          p.UpdatedAt,
	}
}

// SealCredentialBundle JSON-encodes and encrypts bundle for subscription id: the
// sealed value opens only as that subscription's payload.
func (s *Service) SealCredentialBundle(id string, bundle *protocol.CredentialBundle) (string, error) {
	box := s.secretBox()
	if box == nil {
		return "", errors.New("the subscriptions' secret box is not initialized")
	}
	if bundle == nil {
		return "", errors.New("credential bundle is nil")
	}
	raw, err := json.Marshal(bundle)
	if err != nil {
		return "", fmt.Errorf("marshal credential bundle: %w", err)
	}
	sealed, err := box.Seal(secrets.Subscription(id), string(raw))
	if err != nil {
		return "", fmt.Errorf("seal credential bundle: %w", err)
	}
	return sealed, nil
}

// OpenCredentialBundle decrypts and decodes a stored Subscription's encrypted
// payload. A payload sealed for another subscription fails with secrets.ErrWrongRecord.
func (s *Service) OpenCredentialBundle(p store.Subscription) (*protocol.CredentialBundle, error) {
	box := s.secretBox()
	if box == nil {
		return nil, errors.New("the subscriptions' secret box is not initialized")
	}
	if strings.TrimSpace(p.EncryptedPayload) == "" {
		return nil, errors.New("subscription has an empty encrypted payload")
	}
	pt, err := box.Open(secrets.Subscription(p.ID), p.EncryptedPayload)
	if err != nil {
		return nil, fmt.Errorf("open the bundle of subscription %q: %w", p.Name, err)
	}
	var b protocol.CredentialBundle
	if err := json.Unmarshal([]byte(pt), &b); err != nil {
		return nil, fmt.Errorf("unmarshal credential bundle: %w", err)
	}
	return &b, nil
}

// BroadcastChanged tells browsers the subscriptions changed: their list, and the
// fleet's accounts (the subscriptions are the fleet's accounts: their names, states and
// keepers follow), and re-assigns the keepers.
func (s *Service) BroadcastChanged(ctx context.Context) {
	if s == nil || s.st == nil {
		return
	}
	subs, err := s.st.ListSubscriptions(ctx, store.SubscriptionFilter{})
	if err != nil {
		return
	}
	s.updates.Broadcast(protocol.FleetKindSubscriptions, s.metas(ctx, subs))
	s.onAccounts(ctx)
	s.AssignKeepersSoon()
}
