/**
 * Pure Agent Blame gutter logic: which range a line is in, what its label says, how its
 * confidence shows, and where its links go.
 */
import { displayId } from '../../shared/DisplayId';
import type { BlameRange, Confidence, ProvenanceComment, ProvenanceMerge } from './provenance.models';

/** The range holding a 1-based line (ranges sorted by start), by binary search. */
export function rangeAt(ranges: readonly BlameRange[], line: number): BlameRange | undefined {
  let lo = 0;
  let hi = ranges.length - 1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    const r = ranges[mid];
    if (line < r.start) hi = mid - 1;
    else if (line > r.end) lo = mid + 1;
    else return r;
  }
  return undefined;
}

/** "I7QK3M · claude · turn 4": the issue (else the task), the agent, the turn. */
export function blameLabel(range: BlameRange, merge: ProvenanceMerge | undefined): string {
  const parts: string[] = [];
  const who = merge?.issue_sid || merge?.task_sid;
  if (who) parts.push(displayId(who));
  if (merge?.agent) parts.push(merge.agent);
  if (range.seq) parts.push(`turn ${range.seq}`);
  return parts.join(' · ') || 'Syre';
}

/** How a range is drawn: exact and trailer solid, a fingerprint dashed and faded; none blank. */
export type BlameTone = 'solid' | 'trailer' | 'probable' | 'none';

export function blameTone(c: Confidence): BlameTone {
  switch (c) {
    case 'exact':
      return 'solid';
    case 'trailer':
      return 'trailer';
    case 'fingerprint':
      return 'probable';
    case 'none':
      return 'none';
  }
}

/** What the confidence says in words (never "certain" for a fingerprint). */
export function confidenceText(c: Confidence): string {
  switch (c) {
    case 'exact':
      return 'Exact: the commit is the recorded merge';
    case 'trailer':
      return 'Via trailers: the commit names the work in its Syre-Issue / Syre-Chat trailers';
    case 'fingerprint':
      return 'Probable: matched by line fingerprints, not certain';
    case 'none':
      return 'No recorded work explains these lines';
  }
}

/** A stable color slot (0..5) per merge, so neighbouring ranges of different work differ. */
export function mergeHue(mergeId: string): number {
  let h = 0;
  for (let i = 0; i < mergeId.length; i++) h = (h * 31 + mergeId.charCodeAt(i)) >>> 0;
  return h % 6;
}

/** The chat view at a turn: `/<chat sid>?turn=<turn id>`. */
export function turnHref(chatSid: string, turnId?: string): string {
  const base = `/${encodeURIComponent(chatSid.toLowerCase())}`;
  return turnId ? `${base}?turn=${encodeURIComponent(turnId)}` : base;
}

/** The issue (or task) link of a merge. */
export function workHref(merge: ProvenanceMerge): string | null {
  const sid = merge.issue_sid || merge.task_sid;
  return sid ? `/${encodeURIComponent(sid.toLowerCase())}` : null;
}

/** Where a review comment is, as the blamed line's detail says it. */
export function commentWhere(c: ProvenanceComment): string {
  switch (c.anchor) {
    case 'line':
      return 'on this line';
    case 'hunk':
      return c.start && c.end && c.end !== c.start ? `on lines ${c.start}–${c.end}` : c.start ? `on line ${c.start}` : 'on this change';
    case 'file':
    case undefined:
      return 'on the file';
  }
}

/** A review comment's round and status: "round 2 · outdated", "resolved". */
export function commentMeta(c: ProvenanceComment): string {
  return [c.round ? `round ${c.round}` : '', c.status].filter(Boolean).join(' · ');
}

/** One gutter cell: the range and whether its label shows on this line. */
export interface BlameCell {
  range: BlameRange;
  /** The range's first line, or the first line in view of a range that starts above. */
  label: boolean;
  /** The range's last line (its block ends under it). */
  last: boolean;
}

export function blameCell(ranges: readonly BlameRange[], line: number | null, firstVisible: boolean): BlameCell | null {
  if (line === null) return null;
  const range = rangeAt(ranges, line);
  if (!range || range.confidence === 'none') return null;
  return { range, label: line === range.start || firstVisible, last: line === range.end };
}
