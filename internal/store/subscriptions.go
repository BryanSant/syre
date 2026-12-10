package store

import (
	"context"
	"errors"
	"time"

	"github.com/BryanSant/syre/internal/ids"
	"github.com/BryanSant/syre/internal/protocol"
)

// NewSubscriptionID is a fresh subscription id. The id is assigned before the
// subscription's bundle is sealed, because the sealed payload is bound to it.
func NewSubscriptionID() string { return "sub_" + ids.UUID() }

// ErrStale means a record changed between the read a write was based on and the write.
var ErrStale = errors.New("record changed since it was read")

// Subscription is one agent account (a subscription sign-in or an API key) the whole
// fleet shares, its secrets stored encrypted at rest on the hub
// (docs/design/subscriptions.md).
type Subscription struct {
	// ID is the subscription's stable identity: its encrypted payload is bound to it.
	ID                 string                        `json:"id"`
	Name               string                        `json:"name"`
	Provider           string                        `json:"provider"`
	AuthType           protocol.SubscriptionAuthType `json:"auth_type"`
	EncryptedPayload   string                        `json:"-"` // sealed secrets.Box ciphertext; never serialized to JSON
	ExpiresAt          *time.Time                    `json:"expires_at,omitempty"`
	RefreshSupported   bool                          `json:"refresh_supported"`
	Status             protocol.SubscriptionStatus   `json:"status"`
	CooldownUntil      *time.Time                    `json:"cooldown_until,omitempty"`
	CooldownReason     string                        `json:"cooldown_reason,omitempty"`
	MaxConcurrentSlots int                           `json:"max_concurrent_slots"`
	ActiveSlots        int                           `json:"active_slots"`
	// Position is the subscription's place in the person's order, lowest first
	// (ListSubscriptions returns that order). CreateSubscription puts a new one last;
	// only ReorderSubscriptions changes it.
	Position int `json:"position"`
	// DefaultModel and DefaultEffort are what work on the subscription runs with when
	// nothing names a model ("" = the agent's own default).
	DefaultModel  string    `json:"default_model,omitempty"`
	DefaultEffort string    `json:"default_effort,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	// Version counts the row's writes. UpdateSubscription writes only over the
	// version it was given (else ErrStale) and advances it.
	Version int64 `json:"-"`
}

// SubscriptionFilter filters ListSubscriptions results.
type SubscriptionFilter struct {
	Provider string
	Status   protocol.SubscriptionStatus
}

// subscriptionRW is the part of Store that MutateSubscription uses.
type subscriptionRW interface {
	GetSubscription(ctx context.Context, idOrName string) (Subscription, error)
	UpdateSubscription(ctx context.Context, p Subscription) error
}

// mutateTries bounds MutateSubscription's retries of a write that lost a race.
const mutateTries = 8

// MutateSubscription applies fn to the current row of subscription idOrName and writes
// the result when fn reports a change. When another writer changed the row in between
// (ErrStale), it reads the row again and re-applies fn, so fn must derive its change
// from the row it is given, never from an earlier read. It returns the row as written
// (or as read, when fn changed nothing).
func MutateSubscription(ctx context.Context, st subscriptionRW, idOrName string, fn func(p *Subscription) (bool, error)) (Subscription, error) {
	for try := 1; ; try++ {
		p, err := st.GetSubscription(ctx, idOrName)
		if err != nil {
			return Subscription{}, err
		}
		changed, err := fn(&p)
		if err != nil || !changed {
			return p, err
		}
		err = st.UpdateSubscription(ctx, p)
		if err == nil {
			p.Version++
			return p, nil
		}
		if !errors.Is(err, ErrStale) || try == mutateTries {
			return Subscription{}, err
		}
	}
}
