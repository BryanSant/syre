package protocol

import "time"

// CredentialBundle holds the materialized credential artifacts (files and scoped env vars)
// for one subscription. It is encrypted at rest on the hub and transmitted
// only inside scoped task/chat leases or harvest uploads — never logged or sent to browsers.
type CredentialBundle struct {
	Files   map[string][]byte `json:"files,omitempty"`
	EnvVars map[string]string `json:"env_vars,omitempty"`
}

// CredentialLease is attached by the hub to TaskStartPayload and AgentChatOpen so syred
// can materialize ephemeral credentials into an isolated slot directory and wipe them on exit.
type CredentialLease struct {
	SubscriptionID   string            `json:"subscription_id"`
	SubscriptionName string            `json:"subscription_name,omitempty"`
	Provider         string            `json:"provider"`
	Files            map[string][]byte `json:"files,omitempty"`
	EnvVars          map[string]string `json:"env_vars,omitempty"`
}

// SubscriptionAuthType is how a subscription signs in.
type SubscriptionAuthType string

const (
	// SubscriptionAuthOAuthBundle is a CLI's own sign-in: its files, refreshed as they
	// expire, billed to the account's plan.
	SubscriptionAuthOAuthBundle SubscriptionAuthType = "oauth_bundle"
	// SubscriptionAuthLongLivedToken is one token billed to the account's plan that
	// cannot be refreshed: it works until its fixed end or until it is revoked
	// (`claude setup-token`, a GitHub token for Copilot).
	SubscriptionAuthLongLivedToken SubscriptionAuthType = "long_lived_token"
	// SubscriptionAuthAPIKey is a provider API key, billed per token.
	SubscriptionAuthAPIKey SubscriptionAuthType = "api_key"
)

// SubscriptionBilling is what a subscription's use is charged to.
type SubscriptionBilling string

const (
	SubscriptionBillingPlan    SubscriptionBilling = "plan"    // the account's subscription plan and its usage windows
	SubscriptionBillingMetered SubscriptionBilling = "metered" // per token
)

// Billing is what use of a subscription that signs in as t is charged to.
func (t SubscriptionAuthType) Billing() SubscriptionBilling {
	switch t {
	case SubscriptionAuthAPIKey:
		return SubscriptionBillingMetered
	case SubscriptionAuthOAuthBundle, SubscriptionAuthLongLivedToken:
		return SubscriptionBillingPlan
	}
	return SubscriptionBillingPlan
}

// SubscriptionStatus is whether a subscription can be leased.
type SubscriptionStatus string

const (
	SubscriptionStatusActive      SubscriptionStatus = "active"       // leasable
	SubscriptionStatusCoolingDown SubscriptionStatus = "cooling_down" // rate- or usage-limited until its cooldown ends
	SubscriptionStatusExpired     SubscriptionStatus = "expired"      // its sign-in expired or was revoked
	SubscriptionStatusDisabled    SubscriptionStatus = "disabled"     // turned off by a person
)

// SubscriptionMeta is the browser/API-safe view of a subscription.
// It intentionally excludes all secret material.
type SubscriptionMeta struct {
	ID               string               `json:"id"`
	Name             string               `json:"name"`
	Provider         string               `json:"provider"`
	AuthType         SubscriptionAuthType `json:"auth_type"`
	Billing          SubscriptionBilling  `json:"billing"`
	ExpiresAt        *time.Time           `json:"expires_at,omitempty"`
	RefreshSupported bool                 `json:"refresh_supported"`
	// ExpiresSoon: the sign-in cannot be refreshed and ends within the warning time (or
	// has ended), so a person has to replace it.
	ExpiresSoon        bool               `json:"expires_soon,omitzero"`
	Status             SubscriptionStatus `json:"status"`
	CooldownUntil      *time.Time         `json:"cooldown_until,omitempty"`
	CooldownReason     string             `json:"cooldown_reason,omitempty"`
	MaxConcurrentSlots int                `json:"max_concurrent_slots"`
	ActiveSlots        int                `json:"active_slots"`
	// Position is the subscription's place in the person's order (the list is in it):
	// new work uses the first that can take it and moves down as each is used up.
	Position int `json:"position"`
	// DefaultModel and DefaultEffort are what work on the subscription runs with when
	// nothing names a model ("" = the agent's own default).
	DefaultModel  string `json:"default_model,omitempty"`
	DefaultEffort string `json:"default_effort,omitempty"`
	// Orchestrator: the Orchestrator runs on this subscription, with its default model
	// and effort. At most one subscription has it.
	Orchestrator bool      `json:"orchestrator,omitzero"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Subscription harvest & onboarding callback messages (worker <-> hub).
const (
	// MsgAgentLoginCallback (browser -> hub -> worker) forwards a pasted localhost OAuth
	// redirect URL (e.g. http://localhost:<port>/callback?code=...&state=...) so syred can
	// replay the GET against its local CLI callback listener.
	MsgAgentLoginCallback = "agent.login.callback"
	// MsgCredentialHarvestRequest (hub -> worker) asks a worker to harvest an existing
	// host CLI login for Provider and return it as MsgCredentialHarvestResult.
	MsgCredentialHarvestRequest = "credential.harvest.request"
	// MsgCredentialHarvestResult (worker -> hub) carries the harvested CredentialBundle
	// from either a relayed onboarding session or a host import request.
	MsgCredentialHarvestResult = "credential.harvest.result"
)

// AgentLoginCallback delivers a user-pasted localhost OAuth redirect URL to a pending login.
type AgentLoginCallback struct {
	LoginID     string `json:"login_id"`
	WorkerID    string `json:"worker_id,omitempty"`
	CallbackURL string `json:"callback_url"`
}

// MsgCredentialKeep (hub -> worker) hands a worker the subscriptions it keeps:
// it probes their login state and usage and reports them in agent.capabilities. The
// list replaces whatever the worker kept before; every other probe slot is wiped.
const MsgCredentialKeep = "credential.keep"

// CredentialKeep is the full set of subscriptions one worker keeps.
type CredentialKeep struct {
	Leases []CredentialLease `json:"leases"`
}

// MsgCredentialRefresh (hub -> worker) pushes a rotated credential lease to workers so
// already-running chat and task slots atomically rewrite their auth files in place without
// interrupting active sessions.
const MsgCredentialRefresh = "credential.refresh"

// CredentialRefresh carries an updated CredentialLease for active worker slots.
type CredentialRefresh struct {
	Lease CredentialLease `json:"lease"`
}

// CredentialHarvestRequest asks a worker to harvest credentials for Provider from host home.
type CredentialHarvestRequest struct {
	RequestID string `json:"request_id"`
	Provider  string `json:"provider"`
}

// HarvestedCredential is one sign-in or API key discovered for a provider on a host
// (or harvested from a relayed login staging slot).
type HarvestedCredential struct {
	AuthType         SubscriptionAuthType `json:"auth_type,omitempty"`
	Bundle           *CredentialBundle    `json:"bundle,omitempty"`
	ExpiresAt        *time.Time           `json:"expires_at,omitempty"`
	RefreshSupported bool                 `json:"refresh_supported,omitempty"`
	// Source identifies where on the host this credential came from (e.g. ".claude2" or
	// "env:XAI_API_KEY"), used to disambiguate unnamed profiles on the same machine.
	Source string `json:"source,omitempty"`
}

// CredentialHarvestResult returns all harvested credentials (or an error) to the hub.
type CredentialHarvestResult struct {
	RequestID        string                `json:"request_id,omitempty"`
	LoginID          string                `json:"login_id,omitempty"`
	SubscriptionName string                `json:"subscription_name,omitempty"`
	Provider         string                `json:"provider"`
	Found            []HarvestedCredential `json:"found,omitempty"`
	Error            string                `json:"error,omitempty"`
}
