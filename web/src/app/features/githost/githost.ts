import { DELIVERY_MODE_OPTIONS, DeliveryMode } from '../../core/models/review.models';
import { Repo } from '../../core/models/syre.models';

/**
 * Repos the hub hosts (docs/design/githost.md): served over git's smart HTTP at
 * /git/<project>/<repo>.git on the hub, with no remote of their own.
 */

/** Whether the hub hosts the repo. */
export function isHostedRepo(r: Pick<Repo, 'identity'>): boolean {
  return r.identity === 'hosted';
}

/** The delivery modes a hosted repo can use: pull requests need a forge. */
export const HOSTED_DELIVERY_MODES: ReadonlyArray<DeliveryMode> = ['direct', 'keep_branch'];

/** The delivery mode choices of a repo (no PR modes for a hosted one). */
export function deliveryChoicesFor(
  r: Pick<Repo, 'identity'>,
): ReadonlyArray<{ value: DeliveryMode; label: string }> {
  const set = DELIVERY_MODE_OPTIONS.filter((o) => o.value !== '');
  return isHostedRepo(r) ? set.filter((o) => HOSTED_DELIVERY_MODES.includes(o.value)) : set;
}

/** Where a repo lives, for a list row: a hosted repo's clone URL, else its remote. */
export function repoLocation(r: Pick<Repo, 'identity' | 'remote_url' | 'clone_url'>): string {
  return isHostedRepo(r) ? (r.clone_url ?? '') : r.remote_url;
}

/** The git config line that lets `syre git-credential` sign git in to the hub at cloneUrl. */
export function credentialHelperCommand(cloneUrl: string): string {
  try {
    const u = new URL(cloneUrl);
    return `git config --global credential.${u.protocol}//${u.host}.helper '!syre git-credential'`;
  } catch {
    return '';
  }
}
