/**
 * Pure helpers for the question queue (no Angular): ordering, grouping, time and
 * receipt texts. The store keeps the state; these are unit-tested on their own.
 */
import {
  AutopilotRule,
  QuestionAnswer,
  QuestionDelegation,
  QuestionView,
  isPending,
} from '../models/question.models';
import { formatDuration } from '../../shared/duration';
import { parseSid, routeSid } from '../routing/sid-links';

/** Final seconds before an auto-approval or delegated auto-answer commits that trigger Tier 2 escalation. */
export const DEADLINE_ESCALATION_MS = 15_000;
/** Default grace window fallback (10m) when decided_at is absent or invalid. */
export const DEFAULT_GRACE_WINDOW_MS = 600_000;

export type QuestionEscalationReason = 'deadline';

export interface GraceCountdown {
  totalMs: number;
  remainingMs: number;
  remainingSeconds: number;
  /** Percentage of grace window remaining (100 -> 0). */
  percent: number;
  /** True when inside the final DEADLINE_ESCALATION_MS window (never true while held). */
  urgent: boolean;
  /** True when paused on the hub via POST /api/questions/{id}/hold. */
  held: boolean;
}

/** True when a question's countdown is a session Auto-mode permission auto-approval. */
export function isAutoPermissionDelegation(q: Pick<QuestionView, 'kind' | 'delegation'>): boolean {
  const source = q.delegation?.source;
  if (source === 'auto_permission') return true;
  return q.kind === 'permission' && source !== 'orchestrator' && source !== 'recommendation';
}

/** True when a pending delegated question has an Orchestrator or Autopilot proposal ready for review. */
export function hasProposalReview(q: Pick<QuestionView, 'status' | 'kind' | 'delegation'>): boolean {
  return q.status === 'delegated' && q.delegation?.state === 'decided' && !isAutoPermissionDelegation(q);
}

/** Formatted proposed choice label/text for a DelegationDecided proposal. */
export function proposalChoiceLabel(d: QuestionDelegation | undefined): string {
  if (!d) return '';
  if (d.label && d.text) return `${d.label} — ${d.text}`;
  return d.label || d.text || '';
}

/** True when the Orchestrator explicitly escalated this question back to the human. */
export function isOrchestratorEscalated(q: Pick<QuestionView, 'status' | 'delegation'>): boolean {
  return isPending(q) && q.delegation?.state === 'escalated';
}

/** Reason text for an Orchestrator-escalated question (or empty string if none). */
export function orchestratorEscalationReason(q: Pick<QuestionView, 'status' | 'delegation'>): string {
  if (!isOrchestratorEscalated(q)) return '';
  return (q.delegation?.escalation_reason || q.delegation?.note || '').trim();
}

/** True while autopilot has left a pending question with the user (`delegation.stop` says why). */
export function isLeftWithUser(q: Pick<QuestionView, 'status' | 'delegation'>): boolean {
  return q.status === 'open' && q.delegation?.state === 'waiting';
}

/**
 * True for a not-reversible question that waits for the user under autopilot; with a
 * timeout set it carries a deadline (`deliver_at`) or a held remainder.
 */
export function isNotReversibleWait(q: Pick<QuestionView, 'status' | 'delegation'>): boolean {
  return isLeftWithUser(q) && q.delegation?.stop === 'not_reversible';
}

/**
 * What the card says of a question autopilot left with the user: the loop cap's
 * check-in (the hub's own sentence), or that it is not reversible and whether a
 * timeout runs. Empty when autopilot did not stop on it.
 */
export function autopilotStopNotice(
  q: Pick<QuestionView, 'status' | 'delegation'>,
  g: Pick<GraceCountdown, 'held' | 'remainingSeconds'> | null,
): string {
  if (!isLeftWithUser(q)) return '';
  const d = q.delegation;
  switch (d?.stop) {
    case 'loop_cap':
      return d.note || 'Autopilot answered several in a row: checking in';
    case 'not_reversible': {
      const why = 'Not reversible: autopilot left this one with you.';
      if (!g) return why;
      const dur = formatDuration(g.remainingSeconds * 1000) || '0s';
      return g.held
        ? `${why} Its timer is held with ${dur} left; Resume lets autopilot continue.`
        : `${why} If you do not answer in ${dur}, autopilot handles it as a routine question.`;
    }
    case undefined:
      return '';
  }
}

/** What an automatic answer's receipt and the Decisions log call the rule that fired. */
export function autopilotRuleLabel(rule: AutopilotRule | undefined): string {
  switch (rule) {
    case 'recommendation':
      return "the agent's recommendation";
    case 'prose_confident_recommendation':
      return "the agent's own recommendation, read from its message";
    case 'orchestrator':
      return 'the orchestrator decided';
    case 'not_reversible_timeout':
      return 'the not-reversible timeout ran out';
    case undefined:
      return '';
  }
}

/** The rule that fired, in two or three words (the Decisions log's badge). */
export function autopilotRuleBadge(rule: AutopilotRule | undefined): string {
  switch (rule) {
    case 'recommendation':
      return 'Agent recommended';
    case 'prose_confident_recommendation':
      return 'Confident reading';
    case 'orchestrator':
      return 'Orchestrator decided';
    case 'not_reversible_timeout':
      return 'Timeout ran out';
    case undefined:
      return '';
  }
}

/** Concise countdown label shared between rail items and full question cards. */
export function graceCountdownLabel(
  q: Pick<QuestionView, 'kind' | 'delegation'>,
  g: Pick<GraceCountdown, 'held' | 'remainingSeconds'>,
): string {
  const dur = formatDuration(g.remainingSeconds * 1000) || '0s';
  if (g.held) return `Timer held · ${dur} left`;
  if (q.delegation?.state === 'waiting') return `Autopilot continues in ${dur}`;
  const verb = isAutoPermissionDelegation(q) ? 'Auto-approving' : 'Auto-answering';
  return `${verb} in ${dur}`;
}

/**
 * Live countdown of a permission auto-approval, a decided answer awaiting delivery, or
 * a not-reversible question's wait for the user; null if nothing counts down.
 */
export function graceCountdown(
  q: Pick<QuestionView, 'status' | 'delegation' | 'hard_stop'>,
  now = Date.now(),
): GraceCountdown | null {
  if (!isPending(q) || q.hard_stop) return null;
  const d = q.delegation;
  if (!d || (d.state !== 'decided' && !isNotReversibleWait(q))) return null;
  const held = !!d.held_at;
  if (!held && !d.deliver_at) return null;

  const endMs = d.deliver_at ? Date.parse(d.deliver_at) : Number.NaN;
  if (!held && Number.isNaN(endMs)) return null;

  const rawStart = Date.parse(d.decided_at || d.requested_at || '');
  let totalMs = DEFAULT_GRACE_WINDOW_MS;
  if (!Number.isNaN(endMs)) {
    const startMs = !Number.isNaN(rawStart) && rawStart < endMs ? rawStart : endMs - DEFAULT_GRACE_WINDOW_MS;
    totalMs = Math.max(1000, endMs - startMs);
  } else if (held && typeof d.held_remaining_ms === 'number' && d.held_remaining_ms > 0) {
    totalMs = Math.max(1000, d.held_remaining_ms);
  }

  const remainingMs = held ? Math.max(0, d.held_remaining_ms ?? 0) : Math.max(0, endMs - now);
  const remainingSeconds = Math.ceil(remainingMs / 1000);
  const percent = Math.max(0, Math.min(100, (remainingMs / totalMs) * 100));
  return {
    totalMs,
    remainingMs,
    remainingSeconds,
    percent,
    urgent: !held && remainingMs > 0 && remainingMs <= DEADLINE_ESCALATION_MS,
    held,
  };
}

/**
 * Whether a pending, unsnoozed question has reached Tier 2 escalation: its
 * auto-approval or delegated auto-answer is within ~15s of committing (unless held).
 * Manual questions never escalate and wait calmly indefinitely.
 */
export function questionEscalationReason(
  q: Pick<QuestionView, 'status' | 'snoozed_until' | 'delegation' | 'hard_stop'>,
  now = Date.now(),
  held?: boolean,
): QuestionEscalationReason | null {
  if (!isPending(q) || isSnoozed(q, now)) return null;
  const isHeld = held ?? !!q.delegation?.held_at;
  if (!isHeld) {
    const g = graceCountdown(q, now);
    if (g?.urgent) return 'deadline';
  }
  return null;
}

export function isSnoozed(q: Pick<QuestionView, 'snoozed_until'>, now = Date.now()): boolean {
  return !!q.snoozed_until && Date.parse(q.snoozed_until) > now;
}

/** Active unheld auto-action deadline (ms since epoch), or null if no active countdown. */
export function activeCountdownDeadlineMs(
  q: Pick<QuestionView, 'status' | 'hard_stop' | 'delegation'>,
): number | null {
  if (!isPending(q) || q.hard_stop) return null;
  const d = q.delegation;
  if (!d || (d.state !== 'decided' && !isNotReversibleWait(q)) || d.held_at || !d.deliver_at) return null;
  const ms = Date.parse(d.deliver_at);
  return Number.isNaN(ms) ? null : ms;
}

/** Normalized impact rank: high (2) > medium / empty (1) > low (0). */
export function impactRank(impact?: string): number {
  switch ((impact ?? '').trim().toLowerCase()) {
    case 'high':
      return 2;
    case 'low':
      return 0;
    default:
      return 1;
  }
}

/** Normalized reversibility rank: hard_to_reverse (1) > reversible / empty (0). */
export function reversibilityRank(reversibility?: string): number {
  return (reversibility ?? '').trim().toLowerCase() === 'hard_to_reverse' ? 1 : 0;
}

/** Wait timestamp (ms since epoch) using blocked_since with created_at fallback. */
export function questionWaitMs(q: Pick<QuestionView, 'blocked_since' | 'created_at'>): number {
  const b = q.blocked_since ? Date.parse(q.blocked_since) : Number.NaN;
  if (!Number.isNaN(b)) return b;
  const c = q.created_at ? Date.parse(q.created_at) : Number.NaN;
  return Number.isNaN(c) ? 0 : c;
}

/**
 * Deterministic comparator for pending questions (mirrors internal/controller/questions.go sortQueue):
 *  1. Imminent auto-action countdown (active unheld deliver_at first, soonest expiry first)
 *  2. Downstream blast radius (blocks.length descending)
 *  3. Impact & reversibility (high > medium > low, then hard_to_reverse > reversible)
 *  4. Wait age (blocked_since / created_at oldest first)
 *  5. ID ascending (stable deterministic tie-breaker)
 */
export function comparePendingQuestions(a: QuestionView, b: QuestionView): number {
  const da = activeCountdownDeadlineMs(a);
  const db = activeCountdownDeadlineMs(b);
  if ((da !== null) !== (db !== null)) return da !== null ? -1 : 1;
  if (da !== null && db !== null && da !== db) return da - db;

  const ba = a.blocks?.length ?? 0;
  const bb = b.blocks?.length ?? 0;
  if (ba !== bb) return bb - ba;

  const ia = impactRank(a.impact);
  const ib = impactRank(b.impact);
  if (ia !== ib) return ib - ia;

  const ra = reversibilityRank(a.reversibility);
  const rb = reversibilityRank(b.reversibility);
  if (ra !== rb) return rb - ra;

  const ta = questionWaitMs(a);
  const tb = questionWaitMs(b);
  if (ta !== tb) return ta - tb;

  return a.id.localeCompare(b.id);
}

/**
 * Queue order (same as the hub): pending before closed; snoozed last among pending;
 * then imminent countdown -> downstream blast radius -> impact/reversibility -> wait age.
 */
export function sortQuestions(list: QuestionView[], now = Date.now()): QuestionView[] {
  const bucket = (q: QuestionView) => (!isPending(q) ? 2 : isSnoozed(q, now) ? 1 : 0);
  return [...list].sort((a, b) => {
    const ba = bucket(a);
    const bb = bucket(b);
    if (ba !== bb) return ba - bb;
    if (ba === 2) {
      const d = Date.parse(b.updated_at) - Date.parse(a.updated_at);
      return !Number.isNaN(d) && d !== 0 ? d : a.id.localeCompare(b.id);
    }
    return comparePendingQuestions(a, b);
  });
}

/** Whether a pending question can be dismissed without messaging the agent. */
export function isQuestionDismissible(q: Pick<QuestionView, 'source' | 'abandoned' | 'status'>): boolean {
  return isPending(q) && (q.source === 'prose' || q.source === 'observed' || (q.source === 'ask_user' && !!q.abandoned));
}

/** Syre issue IDs as stored (i7qk3m) or shown (I7QK3M), also as the ID of an ID-slug reference. */
const SYRE_ISSUE_ID_RE = /\b(i[0-9a-hjkmnp-tv-z]{5,12}|I[0-9A-HJKMNP-TV-Z]{5,12})\b/g;
const EXTERNAL_ISSUE_ID_RE = /\b([A-Z][A-Z0-9]{1,9}-[0-9A-HJKMNP-TV-Z]{5})\b/g;

/**
 * Normalizes an issue reference so a Syre issue ID matches in any case and with or without
 * its slug (I7QK3M-auth-retry and i7qk3m are both `i7qk3m`); anything else (an external ID)
 * is only trimmed.
 */
export function normalizeIssueRef(ref: string): string {
  const trimmed = ref.trim();
  const sid = routeSid(trimmed);
  return parseSid(sid)?.prefix === 'i' ? sid : trimmed;
}

/**
 * Extracts unique referenced issue IDs (e.g. i7qk3m, SYR-2Q0CH) from text fields. Without a
 * hyphen an ordinary word can look like a Syre issue ID ("inspect"), so one counts only when
 * `isIssue` knows it.
 */
export function extractIssueSids(texts: ReadonlyArray<string | undefined>, isIssue: (sid: string) => boolean): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  const add = (id: string) => {
    const norm = normalizeIssueRef(id);
    if (!norm || seen.has(norm)) return;
    seen.add(norm);
    out.push(norm);
  };
  for (const text of texts) {
    if (!text) continue;
    for (const m of text.matchAll(SYRE_ISSUE_ID_RE)) {
      const sid = normalizeIssueRef(m[1]);
      if (isIssue(sid)) add(sid);
    }
    for (const m of text.matchAll(EXTERNAL_ISSUE_ID_RE)) add(m[1]);
  }
  return out;
}

/**
 * Candidate cross-session grouping keys for a question: its non-chat group_key,
 * issue references in refs, and issue SIDs mentioned in its text fields.
 */
export function questionGroupKeys(q: QuestionView, isIssue: (sid: string) => boolean): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  const add = (key: string) => {
    const k = key.trim();
    if (!k || seen.has(k)) return;
    seen.add(k);
    out.push(k);
  };
  if (q.group_key && !q.group_key.startsWith('chat:')) {
    if (q.group_key.startsWith('issue:')) {
      add(`issue:${normalizeIssueRef(q.group_key.slice('issue:'.length))}`);
    } else {
      add(q.group_key);
    }
  }
  for (const r of q.refs ?? []) {
    if (r.kind === 'issue' && r.ref) {
      add(`issue:${normalizeIssueRef(r.ref)}`);
    }
  }
  for (const sid of extractIssueSids([q.prompt, q.context, q.why_now, q.group_label], isIssue)) {
    add(`issue:${sid}`);
  }
  return out;
}

/** What the answer was, for receipts ("Yes", or the free text). */
export function answerLabel(a: QuestionAnswer | undefined): string {
  if (!a) return '';
  if (a.label && a.text) return `${a.label} — ${a.text}`;
  return a.label || a.text || '';
}

/** The confirmation after answering ("Sent "Yes" with a summary of your side conversation"). */
export function sentMessage(q: QuestionView): string {
  const a = q.answer;
  if (!a) return '';
  const what = `“${answerLabel(a)}”`;
  if (a.reverted) return `Reverted to checkpoint and resumed with ${what}`;
  if (a.correction) return `Sent the correction ${what} to the agent`;
  if (a.preparing) return `Sending ${what}… writing a summary of your side conversation`;
  const by =
    a.by?.actor === 'orchestrator'
      ? 'The orchestrator sent'
      : a.by?.actor === 'system'
        ? 'Autopilot sent'
        : 'Sent';
  const summary = a.summary ? ' with a summary of your side conversation' : '';
  if (!a.delivered_at) return `${by} ${what}${summary}; the agent gets it before its next turn`;
  const how = a.delivery === 'note' ? ' (as a note before its next turn)' : '';
  return `${by} ${what}${summary}${how}`;
}

/**
 * True when a key event comes from a text field (the queue's keys must not fire). A
 * checkbox is not typed into: the keys work from it.
 */
export function fromTextField(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null;
  if (!el || typeof el.tagName !== 'string') return false;
  const tag = el.tagName.toLowerCase();
  if (tag === 'input' && (el as HTMLInputElement).type === 'checkbox') return false;
  return tag === 'input' || tag === 'textarea' || tag === 'select' || el.isContentEditable;
}
