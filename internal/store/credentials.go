package store

import (
	"context"
	"errors"
	"time"

	"github.com/BryanSant/syre/internal/ids"
)

// CredentialProfile auth_type values.
const (
	CredAuthOAuthBundle = "oauth_bundle"
	CredAuthDeviceFlow  = "device_flow"
	CredAuthAPIKey      = "api_key"
)

// CredentialProfile status values.
const (
	CredStatusActive      = "active"
	CredStatusCoolingDown = "cooling_down"
	CredStatusExpired     = "expired"
	CredStatusDisabled    = "disabled"
)

// NewCredentialProfileID is a fresh credential profile id. The id is assigned before the
// profile's bundle is sealed, because the sealed payload is bound to it.
func NewCredentialProfileID() string { return "cred_" + ids.UUID() }

// ErrStale means a record changed between the read a write was based on and the write.
var ErrStale = errors.New("record changed since it was read")

// CredentialProfile is a named, hub-managed subscription or API-key credential stored
// encrypted at rest in the Credential Vault (docs/design/credential-vault.md).
type CredentialProfile struct {
	// ID is the profile's stable identity: its encrypted payload is bound to it.
	ID                 string     `json:"id"`
	Name               string     `json:"name"`
	Provider           string     `json:"provider"`
	AuthType           string     `json:"auth_type"`
	EncryptedPayload   string     `json:"-"` // sealed secrets.Box ciphertext; never serialized to JSON
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
	RefreshSupported   bool       `json:"refresh_supported"`
	Status             string     `json:"status"`
	CooldownUntil      *time.Time `json:"cooldown_until,omitempty"`
	CooldownReason     string     `json:"cooldown_reason,omitempty"`
	MaxConcurrentSlots int        `json:"max_concurrent_slots"`
	ActiveSlots        int        `json:"active_slots"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	// Version counts the row's writes. UpdateCredentialProfile writes only over the
	// version it was given (else ErrStale) and advances it.
	Version int64 `json:"-"`
}

// CredentialProfileFilter filters ListCredentialProfiles results.
type CredentialProfileFilter struct {
	Provider string
	Status   string
}

// credentialProfileRW is the part of Store that MutateCredentialProfile uses.
type credentialProfileRW interface {
	GetCredentialProfile(ctx context.Context, idOrName string) (CredentialProfile, error)
	UpdateCredentialProfile(ctx context.Context, p CredentialProfile) error
}

// mutateTries bounds MutateCredentialProfile's retries of a write that lost a race.
const mutateTries = 8

// MutateCredentialProfile applies fn to the current row of profile idOrName and writes
// the result when fn reports a change. When another writer changed the row in between
// (ErrStale), it reads the row again and re-applies fn, so fn must derive its change
// from the row it is given, never from an earlier read. It returns the row as written
// (or as read, when fn changed nothing).
func MutateCredentialProfile(ctx context.Context, st credentialProfileRW, idOrName string, fn func(p *CredentialProfile) (bool, error)) (CredentialProfile, error) {
	for try := 1; ; try++ {
		p, err := st.GetCredentialProfile(ctx, idOrName)
		if err != nil {
			return CredentialProfile{}, err
		}
		changed, err := fn(&p)
		if err != nil || !changed {
			return p, err
		}
		err = st.UpdateCredentialProfile(ctx, p)
		if err == nil {
			p.Version++
			return p, nil
		}
		if !errors.Is(err, ErrStale) || try == mutateTries {
			return CredentialProfile{}, err
		}
	}
}
