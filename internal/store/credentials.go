package store

import "time"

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

// CredentialProfile is a named, hub-managed subscription or API-key credential stored
// encrypted at rest in the Credential Vault (docs/design/credential-vault.md).
type CredentialProfile struct {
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
}

// CredentialProfileFilter filters ListCredentialProfiles results.
type CredentialProfileFilter struct {
	Provider string
	Status   string
}
