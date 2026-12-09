import type { FleetAccount } from '../../core/models/agent-chat.models';
import type { SubscriptionMeta, SubscriptionProviderId } from '../../core/models/subscription.models';
import type { Worker } from '../../core/models/syre.models';

/** The Add Agent wizard's steps, in order. */
export type AddAgentStep = 'pick' | 'install' | 'sign_in' | 'check';

/** How the new subscription signs in: the agent's own sign-in, or an API key. */
export type SignInWay = 'sign_in' | 'api_key';

/** The health check of a new subscription, as its keeper reports it. */
export type AgentHealth = 'waiting' | 'ready' | 'signed_out';

/** Whether the machine reports the agent's CLI installed. */
export function installedOn(worker: Pick<Worker, 'agents'> | undefined, agent: SubscriptionProviderId): boolean {
  return !!worker?.agents?.includes(agent);
}

/** A name no subscription has yet: "Claude · box", then "Claude · box 2", ... */
export function freshSubscriptionName(label: string, machine: string, taken: readonly SubscriptionMeta[]): string {
  const base = machine ? `${label} · ${machine}` : label;
  const names = new Set(taken.map((s) => s.name));
  if (!names.has(base)) return base;
  for (let i = 2; ; i++) {
    if (!names.has(`${base} ${i}`)) return `${base} ${i}`;
  }
}

/**
 * The new subscription's health: ready once a machine reports it signed in and able to
 * chat; signed out when it reports the sign-in refused.
 */
export function subscriptionHealth(account: FleetAccount | undefined): AgentHealth {
  if (!account) return 'waiting';
  switch (account.auth?.state) {
    case 'logged_out':
      return 'signed_out';
    case 'ok':
    case 'expiring':
      return account.chat_supported ? 'ready' : 'waiting';
    case 'unknown':
    case undefined:
      return 'waiting';
  }
}

/**
 * Whether first run should offer the wizard: machines are connected and settled, and no
 * agent is signed in on any of them.
 */
export function shouldOfferAddAgent(opts: {
  loaded: boolean;
  onlineMachines: number;
  subscriptions: number;
}): boolean {
  return opts.loaded && opts.onlineMachines > 0 && opts.subscriptions === 0;
}
