import type { SubscriptionMeta } from '../../core/models/subscription.models';

/** ids with the one at from moved to stand at to (a new list; out of range changes nothing). */
export function moveTo(ids: readonly string[], from: number, to: number): string[] {
  const out = [...ids];
  if (from < 0 || from >= out.length || to < 0 || to >= out.length || from === to) return out;
  const [id] = out.splice(from, 1);
  out.splice(to, 0, id!);
  return out;
}

/**
 * The installed agents no subscription is for, listed under the subscriptions in the
 * hub's ranking (order: by the person's use, then by how widely each is used); one the
 * ranking does not name comes last, by name.
 */
export function agentsWithoutSubscription(
  installed: Iterable<string>,
  subscriptions: readonly SubscriptionMeta[],
  order: readonly string[] = [],
): string[] {
  const have = new Set<string>(subscriptions.map((p) => p.provider));
  const rank = (a: string) => {
    const i = order.indexOf(a);
    return i < 0 ? order.length : i;
  };
  return [...new Set(installed)]
    .filter((a) => a && a !== 'shell' && !have.has(a))
    .sort((a, b) => rank(a) - rank(b) || a.localeCompare(b));
}

/**
 * The agents the footer leaves out: those a person set aside, and those whose every
 * subscription is turned off.
 */
export function agentsOutOfTheFooter(
  inactiveAgents: readonly string[],
  subscriptions: readonly SubscriptionMeta[],
): Set<string> {
  const out = new Set<string>(inactiveAgents);
  const on = new Set<string>();
  const off = new Set<string>();
  for (const p of subscriptions) (p.status === 'disabled' ? off : on).add(p.provider);
  for (const a of off) if (!on.has(a)) out.add(a);
  return out;
}
