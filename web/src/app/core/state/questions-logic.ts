/**
 * Pure helpers for the question queue (no Angular): ordering, grouping, time and
 * receipt texts. The store keeps the state; these are unit-tested on their own.
 */
import { QuestionAnswer, QuestionDelegation, QuestionView, isPending } from '../models/question.models';
import { parseSid, routeSid } from '../routing/sid-links';

export interface QuestionGroup {
  key: string;
  label: string;
  items: QuestionView[];
}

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

/** Concise countdown label shared between rail items and full question cards. */
export function graceCountdownLabel(
  q: Pick<QuestionView, 'kind' | 'delegation'>,
  g: Pick<GraceCountdown, 'held' | 'remainingSeconds'>,
): string {
  const dur = formatDuration(g.remainingSeconds);
  if (g.held) return `Timer held · ${dur} left`;
  const verb = isAutoPermissionDelegation(q) ? 'Auto-approving' : 'Auto-answering';
  return `${verb} in ${dur}`;
}

/** Live grace countdown for a permission auto-approval or delegated question awaiting auto-delivery, or null if none. */
export function graceCountdown(
  q: Pick<QuestionView, 'status' | 'delegation' | 'hard_stop'>,
  now = Date.now(),
): GraceCountdown | null {
  if (!isPending(q) || q.hard_stop) return null;
  const d = q.delegation;
  if (!d || d.state !== 'decided') return null;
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
  if (!d || d.state !== 'decided' || d.held_at || !d.deliver_at) return null;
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
  return isPending(q) && (q.source === 'prose' || (q.source === 'ask_user' && !!q.abandoned));
}

/** Syre issue IDs as stored (i7qk3m) or shown (I7QK3M), also as the ID of an ID-slug reference. */
const SYRE_ISSUE_ID_RE = /\b(i[0-9a-hjkmnp-tv-z]{5,12}|I[0-9A-HJKMNP-TV-Z]{5,12})\b/g;
const EXTERNAL_TICKET_ID_RE = /\b([A-Z][A-Z0-9]{1,9}-[0-9A-HJKMNP-TV-Z]{5})\b/g;

/**
 * Normalizes a ticket reference so a Syre issue ID matches in any case and with or without
 * its slug (I7QK3M-auth-retry and i7qk3m are both `i7qk3m`); anything else (an external ID)
 * is only trimmed.
 */
export function normalizeTicketRef(ref: string): string {
  const trimmed = ref.trim();
  const sid = routeSid(trimmed);
  return parseSid(sid)?.prefix === 'i' ? sid : trimmed;
}

/**
 * Extracts unique referenced ticket IDs (e.g. i7qk3m, SYR-2Q0CH) from text fields. Without a
 * hyphen an ordinary word can look like a Syre issue ID ("inspect"), so one counts only when
 * `isTicket` knows it.
 */
export function extractTicketSids(texts: ReadonlyArray<string | undefined>, isTicket: (sid: string) => boolean): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  const add = (id: string) => {
    const norm = normalizeTicketRef(id);
    if (!norm || seen.has(norm)) return;
    seen.add(norm);
    out.push(norm);
  };
  for (const text of texts) {
    if (!text) continue;
    for (const m of text.matchAll(SYRE_ISSUE_ID_RE)) {
      const sid = normalizeTicketRef(m[1]);
      if (isTicket(sid)) add(sid);
    }
    for (const m of text.matchAll(EXTERNAL_TICKET_ID_RE)) add(m[1]);
  }
  return out;
}

/**
 * Candidate cross-session grouping keys for a question: its non-chat group_key,
 * ticket references in refs, and ticket SIDs mentioned in its text fields.
 */
export function questionGroupKeys(q: QuestionView, isTicket: (sid: string) => boolean): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  const add = (key: string) => {
    const k = key.trim();
    if (!k || seen.has(k)) return;
    seen.add(k);
    out.push(k);
  };
  if (q.group_key && !q.group_key.startsWith('chat:')) {
    if (q.group_key.startsWith('ticket:')) {
      add(`ticket:${normalizeTicketRef(q.group_key.slice('ticket:'.length))}`);
    } else {
      add(q.group_key);
    }
  }
  for (const r of q.refs ?? []) {
    if (r.kind === 'ticket' && r.ref) {
      add(`ticket:${normalizeTicketRef(r.ref)}`);
    }
  }
  for (const sid of extractTicketSids([q.prompt, q.context, q.why_now, q.group_label], isTicket)) {
    add(`ticket:${sid}`);
  }
  return out;
}

/** Groups (by ticket, else chat) in queue order: a group sits where its first question is. */
export function groupQuestions(sorted: QuestionView[]): QuestionGroup[] {
  const groups: QuestionGroup[] = [];
  const byKey = new Map<string, QuestionGroup>();
  for (const q of sorted) {
    const key = q.group_key || `chat:${q.chat_id}`;
    let g = byKey.get(key);
    if (!g) {
      g = { key, label: q.group_label || q.chat_title || q.chat_sid || 'Questions', items: [] };
      byKey.set(key, g);
      groups.push(g);
    }
    g.items.push(q);
  }
  return groups;
}

/** "45s", "12m", "3h 5m", "2d" since an ISO time. */
export function formatSince(iso: string | undefined, now = Date.now()): string {
  if (!iso) return '';
  const s = Math.max(0, Math.round((now - Date.parse(iso)) / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return m % 60 ? `${h}h ${m % 60}m` : `${h}h`;
  return `${Math.floor(h / 24)}d`;
}

/** "12m 30s" for durations in seconds (metrics). */
export function formatDuration(seconds: number): string {
  if (!seconds || seconds < 1) return '0s';
  const s = Math.round(seconds);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return s % 60 ? `${m}m ${s % 60}s` : `${m}m`;
  const h = Math.floor(m / 60);
  return m % 60 ? `${h}h ${m % 60}m` : `${h}h`;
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

/** Index after moving by delta in a list of n (clamped). */
export function moveIndex(cur: number, delta: number, n: number): number {
  if (n <= 0) return -1;
  if (cur < 0) return delta > 0 ? 0 : n - 1;
  return Math.min(n - 1, Math.max(0, cur + delta));
}

/** Keyboard action of the question queue for a key event (null = not ours). */
export type QueueKey =
  | { kind: 'move'; delta: number }
  | { kind: 'pick'; index: number }
  | { kind: 'ask' }
  | { kind: 'delegate' };

export function queueKey(ev: Pick<KeyboardEvent, 'key' | 'metaKey' | 'ctrlKey' | 'altKey'>): QueueKey | null {
  if (ev.metaKey || ev.ctrlKey || ev.altKey) return null;
  switch (ev.key) {
    case 'j':
    case 'ArrowDown':
      return { kind: 'move', delta: 1 };
    case 'k':
    case 'ArrowUp':
      return { kind: 'move', delta: -1 };
    case '?':
      return { kind: 'ask' };
    case 'o':
      return { kind: 'delegate' };
  }
  if (/^[1-9]$/.test(ev.key)) return { kind: 'pick', index: Number(ev.key) - 1 };
  return null;
}

/** True when a key event comes from a text field (the queue's keys must not fire). */
export function fromTextField(target: EventTarget | null): boolean {
  const el = target as HTMLElement | null;
  if (!el || typeof el.tagName !== 'string') return false;
  const tag = el.tagName.toLowerCase();
  return tag === 'input' || tag === 'textarea' || tag === 'select' || el.isContentEditable;
}
