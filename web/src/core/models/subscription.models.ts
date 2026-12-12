import type { LoginFlowKind } from './agent-chat.models';

export type SubscriptionProviderId = 'claude' | 'codex' | 'copilot' | 'grok' | 'agy' | 'muse' | 'opencode' | 'kiro' | 'pi';
/**
 * How a subscription signs in: the agent's own sign-in (refreshed as it expires), a
 * long-lived token on the account's plan (`claude setup-token`; never refreshed, it ends
 * on a fixed day), or an API key (billed per token).
 */
export type SubscriptionAuthType = 'oauth_bundle' | 'long_lived_token' | 'api_key';
/** What a subscription's use is charged to: the account's plan, or per token. */
export type SubscriptionBilling = 'plan' | 'metered';
export type SubscriptionStatus = 'active' | 'cooling_down' | 'expired' | 'disabled';

export interface SubscriptionProviderInfo {
  id: SubscriptionProviderId;
  label: string;
  /** The company whose website the subscription signs in on ("Sign in on Anthropic's website"). */
  vendor: string;
  /** External billing / credit top-up page for API-key or prepaid accounts, when one exists. */
  billingUrl?: string;
}

export const SUBSCRIPTION_PROVIDERS: ReadonlyArray<SubscriptionProviderInfo> = [
  { id: 'claude', label: 'Claude', vendor: 'Anthropic', billingUrl: 'https://console.anthropic.com/settings/billing' },
  { id: 'codex', label: 'Codex', vendor: 'OpenAI', billingUrl: 'https://platform.openai.com/settings/organization/billing/overview' },
  { id: 'copilot', label: 'Copilot', vendor: 'GitHub', billingUrl: 'https://github.com/settings/billing' },
  { id: 'grok', label: 'Grok', vendor: 'xAI', billingUrl: 'https://console.x.ai' },
  { id: 'agy', label: 'Antigravity', vendor: 'Google', billingUrl: 'https://aistudio.google.com/spend' },
  { id: 'muse', label: 'Muse', vendor: 'Meta' },
  { id: 'opencode', label: 'OpenCode', vendor: 'OpenCode', billingUrl: 'https://openrouter.ai/credits' },
  { id: 'kiro', label: 'Kiro', vendor: 'AWS' },
  { id: 'pi', label: 'Pi', vendor: 'Pi' },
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

/** The company whose website an agent's subscription signs in on; the agent's id when unknown. */
export function providerVendor(agent: string): string {
  return SUBSCRIPTION_PROVIDERS.find((p) => p.id === agent)?.vendor ?? agent;
}

export function providerBillingUrl(agent: string): string | undefined {
  return SUBSCRIPTION_PROVIDERS.find((p) => p.id === agent)?.billingUrl;
}

export interface SubscriptionMeta {
  id: string;
  name: string;
  provider: SubscriptionProviderId;
  auth_type: SubscriptionAuthType;
  billing: SubscriptionBilling;
  expires_at?: string;
  refresh_supported: boolean;
  /** The sign-in cannot be refreshed and ends within 30 days (or has ended). */
  expires_soon?: boolean;
  status: SubscriptionStatus;
  cooldown_until?: string;
  cooldown_reason?: string;
  max_concurrent_slots: number;
  active_slots: number;
  /** Its place in the person's order (the list is in it): work uses the first that can take it. */
  position: number;
  /** What work on it runs with when nothing names a model (absent: the agent's own default). */
  default_model?: string;
  default_effort?: string;
  /** The Orchestrator runs on this one. At most one has it. */
  orchestrator?: boolean;
  created_at: string;
  updated_at: string;
}

/** The arrangement of the fleet's agents (Roster in Go). */
export interface AgentRoster {
  /** The agents a person set aside. */
  inactive: string[];
  /** Every agent Syre runs, ranked: by the person's recent use, then by how widely each is used. */
  order: string[];
  /** Evidence of use decided at least one place in order. */
  by_use: boolean;
  /** A person put the subscriptions in an order of their own; the hub leaves it alone. */
  arranged: boolean;
  /**
   * Every agent's candidate sign-in kinds (its built-in login flows; empty when it has
   * none), so the sign-in dialog knows the steps it may show before the login starts.
   */
  login_flows: Record<string, LoginFlowKind[]>;
}

export interface CreateSubscriptionRequest {
  name: string;
  provider: SubscriptionProviderId;
  /** A long-lived token or an API key, as the provider gave it: the hub tells which. */
  secret: string;
  /** When the secret ends (a token made before today); unset: the hub's own answer. */
  expires_at?: string;
  max_concurrent_slots?: number;
}

export interface UpdateSubscriptionRequest {
  name?: string;
  status?: SubscriptionStatus;
  clear_cooldown?: boolean;
  max_concurrent_slots?: number;
  /** '' clears it (the agent's own default). */
  default_model?: string;
  default_effort?: string;
  /** Replaces the sign-in with a long-lived token or an API key. */
  secret?: string;
  expires_at?: string;
}

export interface ImportSubscriptionRequest {
  worker_id?: string;
  provider: SubscriptionProviderId;
  name: string;
  max_concurrent_slots?: number;
}

/** How the subscription signs in, in a few words ('' for the agent's own sign-in). */
export function authTypeLabel(t: SubscriptionAuthType): string {
  switch (t) {
    case 'oauth_bundle':
      return '';
    case 'long_lived_token':
      return 'Long-lived token';
    case 'api_key':
      return 'API key';
  }
}

/**
 * When a sign-in that nothing refreshes ends: "Expires Dec 9, 2027", "Expires in 12 days"
 * once the hub says it is soon, "Expired" after ('' for one that is refreshed or has no end).
 */
export function expiryText(s: Pick<SubscriptionMeta, 'expires_at' | 'refresh_supported' | 'expires_soon'>, now: Date): string {
  if (s.refresh_supported || !s.expires_at) return '';
  const at = new Date(s.expires_at);
  if (isNaN(at.getTime())) return '';
  const days = Math.ceil((at.getTime() - now.getTime()) / 86_400_000);
  if (days <= 0) return 'Expired';
  if (s.expires_soon) return days === 1 ? 'Expires tomorrow' : `Expires in ${days} days`;
  return `Expires ${at.toLocaleDateString(undefined, { year: 'numeric', month: 'short', day: 'numeric' })}`;
}
