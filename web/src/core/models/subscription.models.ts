export type SubscriptionProviderId = 'claude' | 'codex' | 'copilot' | 'grok' | 'agy' | 'muse' | 'opencode' | 'kiro' | 'pi';
export type SubscriptionAuthType = 'oauth_bundle' | 'device_flow' | 'api_key';
export type SubscriptionStatus = 'active' | 'cooling_down' | 'expired' | 'disabled';

export interface SubscriptionProviderInfo {
  id: SubscriptionProviderId;
  label: string;
  /** External billing / credit top-up page for API-key or prepaid accounts, when one exists. */
  billingUrl?: string;
}

export const SUBSCRIPTION_PROVIDERS: ReadonlyArray<SubscriptionProviderInfo> = [
  { id: 'claude', label: 'Claude', billingUrl: 'https://console.anthropic.com/settings/billing' },
  { id: 'codex', label: 'Codex', billingUrl: 'https://platform.openai.com/settings/organization/billing/overview' },
  { id: 'copilot', label: 'Copilot', billingUrl: 'https://github.com/settings/billing' },
  { id: 'grok', label: 'Grok', billingUrl: 'https://console.x.ai' },
  { id: 'agy', label: 'Antigravity', billingUrl: 'https://aistudio.google.com/spend' },
  { id: 'muse', label: 'Muse' },
  { id: 'opencode', label: 'OpenCode', billingUrl: 'https://openrouter.ai/credits' },
  { id: 'kiro', label: 'Kiro' },
  { id: 'pi', label: 'Pi' },
];

/**
 * The providers whose browser sign-in the hub can harvest or import (the hub's
 * providers.SignInUnsupported). Kiro keeps its sign-in in a database, so a Kiro
 * subscription is added with an API key.
 */
export const SIGN_IN_SUBSCRIPTION_PROVIDERS: ReadonlyArray<SubscriptionProviderInfo> = SUBSCRIPTION_PROVIDERS.filter(
  (p) => p.id !== 'kiro',
);

export function isSubscriptionProvider(agent: string): agent is SubscriptionProviderId {
  return SUBSCRIPTION_PROVIDERS.some((p) => p.id === agent);
}

export function providerSupportsSignIn(agent: string): boolean {
  return SIGN_IN_SUBSCRIPTION_PROVIDERS.some((p) => p.id === agent);
}

export function providerBillingUrl(agent: string): string | undefined {
  return SUBSCRIPTION_PROVIDERS.find((p) => p.id === agent)?.billingUrl;
}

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
