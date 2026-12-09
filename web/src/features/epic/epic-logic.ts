/**
 * Pure epic integration logic: which of the default branch's heads the panel lists, and
 * what each says.
 */
import type { EpicChild, EpicSync, EpicSyncState } from './epic.models';
import { shortSha } from '../../shared/digest';

/** How many of the default branch's heads the panel lists (the newest). */
export const SHOWN_SYNCS = 4;

/** The default branch's heads to list: the newest first, at most `n`, superseded ones only when nothing else is there. */
export function shownSyncs(syncs: readonly EpicSync[], n = SHOWN_SYNCS): EpicSync[] {
  const newest = [...syncs].reverse();
  const live = newest.filter((s) => s.state !== 'superseded');
  return (live.length > 0 ? live : newest).slice(0, n);
}

/** The sid of the issue resolving a conflict (a child of the epic), else the id given. */
export function resolutionRef(children: readonly EpicChild[], issue: string): string {
  return children.find((c) => c.issue_id === issue)?.sid ?? issue;
}

/** A sync's state in a chip's words. */
export function syncLabel(state: EpicSyncState): string {
  switch (state) {
    case 'pending':
      return 'fetching';
    case 'merged':
      return 'merged';
    case 'conflict':
      return 'conflict';
    case 'resolved':
      return 'resolved';
    case 'failed':
      return 'failed';
    case 'superseded':
      return 'skipped';
  }
}

/** What a sync's chip says on hover. */
export function syncTitle(s: EpicSync): string {
  switch (s.state) {
    case 'pending':
      return s.error || `Bringing ${s.branch}'s head to the hub to merge it`;
    case 'merged':
      return `Merged into the integration branch${s.commit ? ` at ${shortSha(s.commit)}` : ''}`;
    case 'conflict':
      return `Conflicts in ${(s.files ?? []).join(', ')}`;
    case 'resolved':
      return 'Its resolution issue merged it';
    case 'failed':
      return s.error || 'It could not be merged';
    case 'superseded':
      return `A newer head of ${s.branch} came first`;
  }
}
