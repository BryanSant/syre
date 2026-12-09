export type SubscriptionProviderId = 'claude' | 'codex' | 'copilot' | 'grok' | 'agy' | 'muse' | 'opencode' | 'kiro' | 'pi';
export type SubscriptionAuthType = 'oauth_bundle' | 'device_flow' | 'api_key';
export type SubscriptionStatus = 'active' | 'cooling_down' | 'expired' | 'disabled';

export const SUBSCRIPTION_PROVIDERS: ReadonlyArray<{ id: SubscriptionProviderId; label: string }> = [
  { id: 'claude', label: 'Claude' },
  { id: 'codex', label: 'Codex' },
  { id: 'copilot', label: 'Copilot' },
  { id: 'grok', label: 'Grok' },
  { id: 'agy', label: 'Antigravity' },
  { id: 'muse', label: 'Muse' },
  { id: 'opencode', label: 'OpenCode' },
  { id: 'kiro', label: 'Kiro' },
  { id: 'pi', label: 'Pi' },
];

/**
 * The providers whose browser sign-in the hub can harvest or import (the hub's
 * providers.SignInUnsupported). Kiro keeps its sign-in in a database, so a Kiro
 * subscription is added with an API key.
 */
export const SIGN_IN_SUBSCRIPTION_PROVIDERS: ReadonlyArray<{ id: SubscriptionProviderId; label: string }> = SUBSCRIPTION_PROVIDERS.filter(
  (p) => p.id !== 'kiro',
);

export interface SubscriptionMeta {
  id: string;
  name: string;
  provider: SubscriptionProviderId;
  auth_type: SubscriptionAuthType;
  expires_at?: string;
  refresh_supported: boolean;
  status: SubscriptionStatus;
  cooldown_until?: string;
  cooldown_reason?: string;
  max_concurrent_slots: number;
  active_slots: number;
  created_at: string;
  updated_at: string;
}

export interface CreateSubscriptionRequest {
  name: string;
  provider: SubscriptionProviderId;
  auth_type?: SubscriptionAuthType;
  api_key?: string;
  max_concurrent_slots?: number;
}

export interface UpdateSubscriptionRequest {
  name?: string;
  status?: SubscriptionStatus;
  clear_cooldown?: boolean;
  max_concurrent_slots?: number;
  api_key?: string;
}

export interface ImportSubscriptionRequest {
  worker_id?: string;
  provider: SubscriptionProviderId;
  name: string;
  max_concurrent_slots?: number;
}
