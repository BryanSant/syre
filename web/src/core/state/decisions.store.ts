import { createMemo, type Accessor } from 'solid-js';
import type { ShellReminder } from '../models/activity.models';
import type { PolicyProposal } from '../models/syre.models';
import {
  type Hold,
  type OverrideRequest,
  type UserRequest,
  VETO_REASONS,
  type Veto,
  requestImpact,
  resourceLabel,
} from '../models/control.models';
import {
  type ProseStakes,
  type QuestionImpact,
  type QuestionReversibility,
  type QuestionView,
  isPending,
} from '../models/question.models';
import { shortSha } from '../../shared/digest';
import { elapsedSince, formatDuration, timeAgo } from '../../shared/duration';
import type { ControlStore } from './control.store';
import type { FleetStore } from './fleet.store';
import type { QuestionsStore } from './questions.store';
import {
  activeCountdownDeadlineMs,
  graceCountdown,
  graceCountdownLabel,
  hasProposalReview,
  impactRank,
  isLeftWithUser,
  isOrchestratorEscalated,
  isQuestionDismissible,
  isSnoozed,
  normalizeIssueRef,
  orchestratorEscalationReason,
  proposalChoiceLabel,
  questionEscalationReason,
  questionGroupKeys,
  reversibilityRank,
} from './questions-logic';
import type { WorkItem } from './work-logic';
import type { WorkStore } from './work.store';
import type { IssueStore } from './issue.store';
import { writableSignal } from './orchestrator.store';
import { parseSid } from '../routing/sid-links';
import { displayId } from '../models/issue-label';
import type { DeployStore } from '../../features/deploy/deploy.store';
import type { DeployView } from '../../features/deploy/deploy.models';
import type { RunbookStore } from '../../features/runbook/runbook.store';
import type { ApplicationView } from '../../features/runbook/runbook.models';
import { type PrepareFailure, prepareFailures } from '../../features/checkout/checkout-prep';
import {
  GO_AHEAD_OPTION,
  askKind,
  askKindRowLabel,
  askerName,
  inConfirmBatch,
} from '../../features/questions/question-shape';

/** How long an answered item's receipt shows before the dialog moves on. */
export const ADVANCE_DELAY_MS = 600;
/** The queue section of questions asked by sessions Syre observes but does not run. */
export const OUTSIDE_SECTION = 'Outside Syre';
/** The queue section of items that belong to no project. */
export const NO_PROJECT_SECTION = 'No project';
/** `openKey` while the dialog is open on nothing (the queue is done, or was empty). */
const NO_ENTRY = 'none';
/** Max number of recent decided receipts shown in the Decisions rail. */
export const RECENT_DECIDED_LIMIT = 5;

export type DecisionKind =
  | 'question'
  | 'request'
  | 'veto'
  | 'review'
  | 'override'
  | 'policy'
  | 'shells'
  | 'deploy'
  | 'runbook'
  | 'prepare';

/** Ownership state of a decision item in the Decisions rail and dialog. */
export type DecisionOwnership = 'waiting_on_you' | 'auto_approving' | 'auto_deciding' | 'decided';

/** Human-readable badge label for a decision ownership state. */
export function decisionOwnershipLabel(ownership: DecisionOwnership): string {
  switch (ownership) {
    case 'waiting_on_you':
      return 'Waiting on you';
    case 'auto_approving':
      return 'Auto-approving';
    case 'auto_deciding':
      return 'Auto-deciding';
    case 'decided':
      return 'Decided';
  }
}

/** One item in the Decisions queue, as every list and the dialog show it. */
export interface DecisionEntry {
  /** q:<question id> · r:<request id> · v:<veto id> · o:<override id> · rv:<work item id> · sh:<session key> · d:<deploy id> · ap:<runbook application id> · pr:<issue id> */
  key: string;
  kind: DecisionKind;
  /** Ownership badge/segment distinguishing human-gated, auto-countdown, and resolved receipts. */
  ownership: DecisionOwnership;
  /** P1 interrupt, P2 decision, P3 notify (ui-paradigms §4.8); ASK for tool approvals. */
  tag: 'P1' | 'P2' | 'P3' | 'ASK';
  title: string;
  meta: string;
  at: string;
  /** The queue section it is listed under: its project, "Outside Syre", or "No project". */
  section: string;
  /** Its kind as the queue row names it: confirm, choice, pick any, open, prompt, permission, request… */
  kindLabel: string;
  /** A prose question: what a yes could do ('elevated': publish, delete or spend something). */
  stakes?: ProseStakes;
  /** Who asks: "Claude", "Orchestrator", "Claude in a terminal". */
  who: string;
  /** The machine it waits on, when it has one. */
  machine?: string;
  /** Short id shown and used as a test hook (q…, rq…, o…, t…). */
  sid: string;
  /** Still pending (answered questions keep their receipt a moment or appear under Decided). */
  pending: boolean;
  /** The task or chat it is about. */
  sessionId?: string;
  /** Blocking impact for open requests (1, +2 for orchestrator). */
  impact?: number;
  /** Declared decision impact for questions ('low' | 'medium' | 'high'). */
  questionImpact?: QuestionImpact | (string & {});
  /** Declared reversibility for questions ('reversible' | 'hard_to_reverse'). */
  reversibility?: QuestionReversibility | (string & {});
  /** Number of downstream issues/items blocked by this question. */
  blocksCount?: number;
  /** Newly arrived and currently showing its brief attention highlight. */
  arrived?: boolean;
  /** Reached Tier 2 escalation (imminent auto-action deadline or unacked veto). */
  escalated?: boolean;
  /** Live draining grace countdown percent (0..100) for auto-approval or delegated auto-answer. */
  gracePercent?: number;
  /** Concise countdown label ("Auto-approving in 45s", "Auto-answering in 45s", or "Timer held · 45s left"). */
  graceLabel?: string;
  /** True when the grace countdown is inside the final urgent window. */
  graceUrgent?: boolean;
  /** True when paused on the hub via POST /api/questions/{id}/hold. */
  graceHeld?: boolean;
  /** True when a pending permission prompt tripped a hard-stop safety valve (manual approval required). */
  hardStop?: boolean;
  /** Optional safety-valve reason explaining why manual approval is required. */
  hardStopReason?: string;
  /** Compact preview of an Orchestrator/Autopilot proposed answer awaiting review. */
  proposalChoice?: string;
  /** Source of the proposed answer ('orchestrator' | 'recommendation'). */
  proposalSource?: 'orchestrator' | 'recommendation';
  /** True when the Orchestrator explicitly escalated this question back to the human. */
  orchestratorEscalated?: boolean;
  /** Reason the Orchestrator escalated this question to the human. */
  orchestratorEscalationReason?: string;
  question?: QuestionView;
  request?: UserRequest;
  veto?: Veto;
  override?: OverrideRequest;
  policy?: PolicyProposal;
  review?: WorkItem;
  shells?: ShellReminder;
  /** A deploy waiting for a person's approval (production, by default). */
  deploy?: DeployView;
  /** A runbook application waiting for a person's approval. */
  runbook?: ApplicationView;
  /** An issue whose run failed in checkout prep (escalated to Decisions). */
  prepare?: PrepareFailure;
}

/** One line for a runbook application awaiting approval: "Runbook api@1a2b3c4d to production". */
export function runbookTitle(a: ApplicationView): string {
  return `Runbook ${a.repo}@${shortSha(a.sha)} to ${a.environment}`;
}

/** One line for a deploy awaiting approval: "Deploy rl7qk3m to production". */
export function deployTitle(d: DeployView): string {
  return `Deploy ${displayId(d.release_sid)} to ${d.environment}`;
}

/** One line for a shells reminder's list: machine, how long idle, and the policy note. */
export function shellsMeta(r: ShellReminder, machine: string | undefined, now = Date.now()): string {
  return [machine, `idle ${elapsedSince(r.idle_since, now)}`, r.note].filter(Boolean).join(' · ');
}

/** A veto's reason label and note. */
export function vetoDetails(v: Pick<Veto, 'reason' | 'note'>): { reason: string; note: string } {
  const id = v.reason || '';
  return { reason: VETO_REASONS.find((r) => r.id === id)?.label ?? id.replace(/_/g, ' '), note: (v.note || '').trim() };
}

/** Whether a veto went unacknowledged past its deadline (the hub says so, or the clock does). */
export function vetoEscalated(v: Veto, now = Date.now()): boolean {
  return !!v.escalated_at || (!v.acked_at && !v.dismissed_at && !!v.ack_deadline && now >= Date.parse(v.ack_deadline));
}

/** One line for what an override request asks: "Lift hold h… on mac for 30m". */
export function overrideTitle(o: OverrideRequest, machine?: string, hold?: Hold): string {
  const where = machine || 'the machine';
  const dur = formatDuration(o.duration_seconds * 1000, { coarse: true });
  switch (o.scope_kind) {
    case 'policy':
      return `Suspend ${o.rules?.join(', ') || 'policy rules'} on ${where} for ${dur}`;
    case 'hold':
      return hold ? `Lift hold ${displayId(hold.sid)} on ${where} for ${dur}` : `Lift a hold on ${where} for ${dur}`;
    case 'session':
      return `Lift the holds on a session on ${where} for ${dur}`;
    case 'machine':
      return `Lift the holds on ${where} for ${dur}`;
  }
  return `Override for ${dur}`;
}

/** What an override's scope covers, for the dialog's Scope row. */
export function overrideScope(o: OverrideRequest, machine?: string, hold?: Hold, session?: string): string {
  const where = machine || 'the machine';
  switch (o.scope_kind) {
    case 'policy':
      return `${where}: suspend ${o.rules?.join(', ') || 'machine policy rules'}`;
    case 'hold':
      return hold ? `Hold ${displayId(hold.sid)} on ${where}: ${hold.summary}` : `A hold on ${where}`;
    case 'session':
      return `The holds on ${session || 'one session'} (${where})`;
    case 'machine':
      return `Every machine and resource hold on ${where}`;
  }
  return o.scope_kind;
}

/**
 * Orders blocking queue items (questions and open requests) deterministically (matching
 * sortQuestions / internal/controller/questions.go):
 *  0. Active before snoozed
 *  1. Imminent auto-action countdown (active unheld deliver_at first, soonest expiry first)
 *  2. Downstream blast radius (blocks.length for questions; orchestrator boost for requests)
 *  3. Impact & reversibility (high > medium > low, hard_to_reverse > reversible)
 *  4. Wait age (oldest first), with key as a stable tie-breaker.
 */
export function sortBlockingEntries(list: readonly DecisionEntry[], now = Date.now()): DecisionEntry[] {
  const bucket = (e: DecisionEntry) => (e.question && isSnoozed(e.question, now) ? 1 : 0);
  const deadline = (e: DecisionEntry) => (e.question ? activeCountdownDeadlineMs(e.question) : null);
  const blastRadius = (e: DecisionEntry) =>
    e.question ? (e.question.blocks?.length ?? 0) : Math.max(0, (e.impact ?? 1) - 1);
  return [...list].sort((a, b) => {
    const ba = bucket(a);
    const bb = bucket(b);
    if (ba !== bb) return ba - bb;

    const da = deadline(a);
    const db = deadline(b);
    if ((da !== null) !== (db !== null)) return da !== null ? -1 : 1;
    if (da !== null && db !== null && da !== db) return da - db;

    const bra = blastRadius(a);
    const brb = blastRadius(b);
    if (bra !== brb) return brb - bra;

    const ia = impactRank(a.question?.impact ?? a.questionImpact);
    const ib = impactRank(b.question?.impact ?? b.questionImpact);
    if (ia !== ib) return ib - ia;

    const ra = reversibilityRank(a.question?.reversibility ?? a.reversibility);
    const rb = reversibilityRank(b.question?.reversibility ?? b.reversibility);
    if (ra !== rb) return rb - ra;

    const d = Date.parse(a.at) - Date.parse(b.at);
    if (!Number.isNaN(d) && d !== 0) return d;
    return a.key.localeCompare(b.key);
  });
}

/** A cross-session group of 2+ open question cards sharing a group_key or referenced issue SID. */
export interface DecisionGroup {
  kind: 'group';
  key: string;
  groupKey: string;
  label: string;
  entries: DecisionEntry[];
  sessionCount: number;
  dismissibleCount: number;
}

/** One row in the Decisions panel: either a single ungrouped card or a cross-session group of 2+ cards. */
export type DecisionListItem =
  | { kind: 'single'; key: string; entry: DecisionEntry }
  | DecisionGroup;

function normalizedGroupKey(groupKey: string | undefined): string {
  if (!groupKey) return '';
  if (groupKey.startsWith('issue:')) {
    return `issue:${normalizeIssueRef(groupKey.slice('issue:'.length))}`;
  }
  return groupKey.trim();
}

/** An issue reference as people see it: a Syre issue ID upper-case (I7QK3M), else as written. */
function shownIssueRef(ref: string): string {
  return parseSid(ref) ? displayId(ref) : ref;
}

function groupLabelFor(sharedKey: string, entries: readonly DecisionEntry[]): string {
  for (const e of entries) {
    const q = e.question;
    if (q?.group_label && normalizedGroupKey(q.group_key) === sharedKey) {
      return q.group_label;
    }
  }
  if (sharedKey.startsWith('issue:')) {
    const ref = sharedKey.slice('issue:'.length);
    for (const e of entries) {
      const match = e.question?.refs?.find(
        (r) => r.kind === 'issue' && normalizeIssueRef(r.ref) === ref && r.title && r.title !== r.ref,
      );
      if (match) return `${shownIssueRef(match.ref)} ${match.title}`;
    }
    return shownIssueRef(ref);
  }
  if (sharedKey.startsWith('task:')) {
    return sharedKey.slice('task:'.length);
  }
  return sharedKey;
}

/**
 * Groups open question cards across sessions when 2+ cards share a group_key or
 * referenced issue (e.g. i7qk3m; `isIssue` says which Syre issue IDs mentioned in text are
 * real issues). Single-card items stay ungrouped in place.
 */
export function groupDecisionEntries(entries: readonly DecisionEntry[], isIssue: (sid: string) => boolean): DecisionListItem[] {
  const n = entries.length;
  if (n === 0) return [];

  const keysByIndex: string[][] = new Array(n);
  const keyToIndices = new Map<string, number[]>();

  // Track chat:-prefixed group_keys only if shared across distinct sessions.
  const chatKeySessions = new Map<string, Set<string>>();
  for (let i = 0; i < n; i++) {
    const e = entries[i];
    if (e.kind !== 'question' || !e.pending || !e.question) continue;
    const gk = e.question.group_key?.trim();
    if (gk && gk.startsWith('chat:')) {
      let s = chatKeySessions.get(gk);
      if (!s) {
        s = new Set();
        chatKeySessions.set(gk, s);
      }
      s.add(e.question.chat_id);
    }
  }

  for (let i = 0; i < n; i++) {
    const e = entries[i];
    if (e.kind !== 'question' || !e.pending || !e.question) {
      keysByIndex[i] = [];
      continue;
    }
    const keys = questionGroupKeys(e.question, isIssue);
    const gk = e.question.group_key?.trim();
    if (gk && gk.startsWith('chat:') && (chatKeySessions.get(gk)?.size ?? 0) > 1 && !keys.includes(gk)) {
      keys.push(gk);
    }
    keysByIndex[i] = keys;
    for (const k of keys) {
      let list = keyToIndices.get(k);
      if (!list) {
        list = [];
        keyToIndices.set(k, list);
      }
      list.push(i);
    }
  }

  // Union-find across entries that share any candidate key.
  const parent = Array.from({ length: n }, (_, i) => i);
  const find = (x: number): number => {
    while (parent[x] !== x) {
      parent[x] = parent[parent[x]];
      x = parent[x];
    }
    return x;
  };
  const unite = (a: number, b: number): void => {
    const ra = find(a);
    const rb = find(b);
    if (ra === rb) return;
    if (ra < rb) parent[rb] = ra;
    else parent[ra] = rb;
  };

  for (const indices of keyToIndices.values()) {
    if (indices.length < 2) continue;
    for (let j = 1; j < indices.length; j++) {
      unite(indices[0], indices[j]);
    }
  }

  const components = new Map<number, number[]>();
  for (let i = 0; i < n; i++) {
    const root = find(i);
    let comp = components.get(root);
    if (!comp) {
      comp = [];
      components.set(root, comp);
    }
    comp.push(i);
  }

  const out: DecisionListItem[] = [];
  const emitted = new Set<number>();
  for (let i = 0; i < n; i++) {
    const root = find(i);
    if (emitted.has(root)) continue;
    emitted.add(root);
    const comp = components.get(root)!;
    if (comp.length < 2) {
      const entry = entries[comp[0]];
      out.push({ kind: 'single', key: entry.key, entry });
      continue;
    }

    const groupEntries = comp.map((idx) => entries[idx]);
    // Pick the first candidate key shared by 2+ entries in this component.
    const keyCounts = new Map<string, number>();
    let sharedKey = '';
    for (const idx of comp) {
      for (const k of keysByIndex[idx]) {
        const nextCount = (keyCounts.get(k) ?? 0) + 1;
        keyCounts.set(k, nextCount);
        if (!sharedKey && nextCount >= 2) sharedKey = k;
      }
    }
    if (!sharedKey) sharedKey = keysByIndex[comp[0]][0] ?? groupEntries[0].key;

    const sessions = new Set<string>();
    let dismissibleCount = 0;
    for (const e of groupEntries) {
      if (e.question) {
        const sid = e.question.chat_id || e.question.task_id;
        if (sid) sessions.add(sid);
        if (isQuestionDismissible(e.question)) dismissibleCount++;
      }
    }

    out.push({
      kind: 'group',
      key: `grp:${sharedKey}`,
      groupKey: sharedKey,
      label: groupLabelFor(sharedKey, groupEntries),
      entries: groupEntries,
      sessionCount: sessions.size,
      dismissibleCount,
    });
  }
  return out;
}

/** When an entry started waiting: a question keeps its blocked time after it is answered. */
function waitingSince(e: DecisionEntry): number {
  const t = Date.parse(e.question?.blocked_since || e.at);
  return Number.isNaN(t) ? 0 : t;
}

/** One project's (or "Outside Syre"'s) entries in the Decisions queue. */
export interface DecisionSection {
  label: string;
  entries: DecisionEntry[];
}

/**
 * The Decisions queue as the dialog and the phone inbox list it: grouped by project,
 * oldest first within a group, the groups in the order of their oldest entry, and
 * "Outside Syre" (observed sessions) last.
 */
export function sectionDecisions(entries: readonly DecisionEntry[]): DecisionSection[] {
  const sorted = [...entries].sort((a, b) => waitingSince(a) - waitingSince(b) || a.key.localeCompare(b.key));
  const sections: DecisionSection[] = [];
  const byLabel = new Map<string, DecisionSection>();
  for (const e of sorted) {
    let section = byLabel.get(e.section);
    if (!section) {
      section = { label: e.section, entries: [] };
      byLabel.set(e.section, section);
      sections.push(section);
    }
    section.entries.push(e);
  }
  const outside = sections.findIndex((x) => x.label === OUTSIDE_SECTION);
  if (outside >= 0) sections.push(...sections.splice(outside, 1));
  return sections;
}

/** What "Go ahead on all N confirms" did: the questions answered and the ones that failed. */
export interface ConfirmBatchResult {
  sent: QuestionView[];
  failed: Array<{ question: QuestionView; error: string }>;
}

/**
 * Picks where the dialog goes after `current` was dealt with: the next pending key after it
 * in the order the user has been walking (wrapping), else any pending key, else none.
 */
export function nextPendingKey(order: readonly string[], pending: readonly string[], current: string): string | null {
  const live = new Set(pending.filter((k) => k !== current));
  if (live.size === 0) return null;
  const i = order.indexOf(current);
  for (let n = 1; n <= order.length; n++) {
    const k = order[(i + n + order.length) % order.length];
    if (live.has(k)) return k;
  }
  return pending.find((k) => k !== current) ?? null;
}

/**
 * Unified queue of items needing judgment — questions, agents' requests, the orchestrator's
 * override requests, vetoes the agent has not acknowledged yet, reviews ready — as one list
 * of entries with ownership segmentation, and the one Decisions dialog that opens on any of
 * them and walks the queue.
 */
export class DecisionsStore {
  /** Whether a Syre issue ID mentioned in a question's text names a known issue. */
  private readonly isIssue = (sid: string): boolean => this.issues.issues().some((t) => t.sid === sid);

  /** Clock for "blocked 12m" and veto escalation; ticked by views that show it. */
  readonly now = writableSignal(Date.now());

  readonly questions: Accessor<QuestionView[]>;
  readonly requests: Accessor<UserRequest[]>;
  readonly holds: Accessor<Hold[]>;
  /** Vetoes the agent has not acknowledged yet (they resolve themselves once it does). */
  readonly vetoes: Accessor<Veto[]>;
  readonly reviews: Accessor<WorkItem[]>;
  /** Override requests (break-glass) from the orchestrator, waiting for a decision. */
  readonly overrides: Accessor<OverrideRequest[]>;
  /** Confirm-mode policy changes waiting for the user. */
  readonly proposals: Accessor<PolicyProposal[]>;
  /** Deploys waiting for a person's approval (the orchestrator cannot approve them). */
  readonly deploys: Accessor<DeployView[]>;
  /** Runbook applications waiting for a person's approval. */
  readonly runbookApps: Accessor<ApplicationView[]>;
  /** Issues whose run failed in checkout prep. */
  readonly prepares: Accessor<PrepareFailure[]>;

  /**
   * Pending entries in priority order: vetoes nobody acknowledged, questions, requests,
   * override requests, vetoes still waiting for the agent, reviews.
   */
  readonly entries: Accessor<DecisionEntry[]>;
  readonly count: Accessor<number>;
  /** Entries grouped across sessions when 2+ open questions share a group_key or issue SID. */
  readonly groupedEntries: Accessor<DecisionListItem[]>;
  /** Pending entries with an active auto-approval or auto-decision countdown, grouped across sessions. */
  readonly autoDecidingEntries: Accessor<DecisionListItem[]>;
  readonly autoDecidingCount: Accessor<number>;
  /** True when every active countdown item is a permission auto-approval. */
  readonly autoSegmentLabel: Accessor<string>;
  /** Pending entries waiting strictly on human judgment (manual / hard-stop), grouped across sessions. */
  readonly waitingEntries: Accessor<DecisionListItem[]>;
  readonly waitingCount: Accessor<number>;
  /** Recent auto-decided or resolved question receipts, newest first. */
  readonly recentDecided: Accessor<DecisionEntry[]>;
  /** Items that block an agent right now (questions and requests). */
  readonly blocking: Accessor<number>;
  readonly empty: Accessor<boolean>;
  /** True while any newly arrived question is in its brief attention highlight window. */
  readonly hasRecentArrival: Accessor<boolean>;
  /** True when any pending Decision entry is escalated (imminent auto-action deadline or unacked veto). */
  readonly hasEscalated: Accessor<boolean>;
  /** Attention level for the top-bar Decisions count pill. */
  readonly pillAttention: Accessor<'escalated' | 'arrived' | null>;

  /** The key the dialog shows (null: closed). Questions follow QuestionsStore's selection. */
  private readonly openKey = writableSignal<string | null>(null);
  /** The dialog shows the "Go ahead on all N confirms" confirmation instead of a decision. */
  readonly batchOpen = writableSignal(false);
  /** The entry last shown, so a resolved request or review keeps its card while the dialog moves on. */
  private readonly shown = writableSignal<DecisionEntry | null>(null);
  private timer: ReturnType<typeof setTimeout> | null = null;

  /** The Questions entry points (chat cards, the classic button) open the same dialog. */
  readonly isOpen: Accessor<boolean>;
  readonly currentKey: Accessor<string | null>;
  /** The dialog's queue by project: what is pending, and the current one while its receipt shows. */
  readonly sections: Accessor<DecisionSection[]>;
  /** The pending queue by project for a page's list, with cross-session groups kept together. */
  readonly listSections: Accessor<Array<{ label: string; items: DecisionListItem[] }>>;
  /** The queue in the order it is listed and walked. */
  readonly queue: Accessor<DecisionEntry[]>;
  /** The pending confirms "Go ahead on all N confirms" would answer, in queue order. */
  readonly confirmBatch: Accessor<QuestionView[]>;
  readonly current: Accessor<DecisionEntry | null>;
  readonly position: Accessor<{ index: number; total: number }>;

  constructor(
    private readonly questionsStore: QuestionsStore,
    private readonly control: ControlStore,
    private readonly work: WorkStore,
    private readonly issues: IssueStore,
    private readonly fleet: FleetStore,
    private readonly deployStore: DeployStore,
    private readonly runbookStore: RunbookStore,
  ) {
    this.questions = createMemo(() => this.questionsStore.pending());
    this.requests = createMemo(() => this.control.requests());
    this.holds = createMemo(() => this.control.holds());
    this.vetoes = createMemo(() => this.control.vetoes());
    this.reviews = createMemo(() => this.work.reviews());
    this.overrides = createMemo(() => this.control.overrides());
    this.proposals = createMemo(() => this.control.proposals());
    this.deploys = createMemo(() => this.deployStore.awaiting());
    this.runbookApps = createMemo(() => this.runbookStore.awaiting());
    // Only escalated issues can have one; every other task frame leaves the queue as it is.
    this.prepares = createMemo(
      () => {
        const waiting = this.issues.issues().filter((i) => i.status === 'awaiting_decision');
        return waiting.length ? prepareFailures(waiting, this.fleet.tasks()) : [];
      },
      {
        equals: (a, b) =>
          a.length === b.length &&
          a.every((f, i) => f.issue === b[i].issue && f.task.id === b[i].task.id && f.at === b[i].at),
      },
    );

    // Machine names only: a heartbeat replaces the worker, not its name.
    const workerNames = createMemo(
      () => {
        const out: Record<string, { name: string }> = {};
        for (const [id, w] of Object.entries(this.fleet.workersById())) out[id] = { name: w.name };
        return out;
      },
      {
        equals: (a, b) => {
          const ka = Object.keys(a);
          return ka.length === Object.keys(b).length && ka.every((k) => a[k].name === b[k]?.name);
        },
      },
    );

    this.entries = createMemo<DecisionEntry[]>(() => {
      const now = this.now();
      const names = workerNames();
      const byId = this.work.byId();
      const holds = this.holds();
      const ago = (iso: string) => timeAgo(iso, now);
      const escalated: DecisionEntry[] = [];
      const waiting: DecisionEntry[] = [];
      for (const v of this.vetoes()) {
        const id = v.chat_id && !v.task_id ? v.chat_id : v.task_id || '';
        const it = id ? byId[id] : undefined;
        const d = vetoDetails(v);
        const late = vetoEscalated(v, now);
        const state = late ? 'not acknowledged' : v.delivered_at ? 'waiting for the agent' : 'sent';
        (late ? escalated : waiting).push({
          key: `v:${v.id}`,
          kind: 'veto',
          ownership: 'waiting_on_you',
          tag: late ? 'P1' : 'P3',
          title: it ? `Vetoed: ${it.title}` : v.summary.replace(/^The user vetoed /, 'Vetoed ').split(' — ')[0],
          meta: [it?.sid, d.reason, ago(v.created_at), state].filter(Boolean).join(' · '),
          at: v.created_at,
          section: it?.projectName || NO_PROJECT_SECTION,
          kindLabel: 'veto',
          who: it?.agent || 'Agent',
          machine: it?.machine || undefined,
          sid: v.sid,
          pending: true,
          sessionId: id || undefined,
          escalated: late,
          veto: v,
        });
      }
      const out: DecisionEntry[] = [...escalated];
      const blocking: DecisionEntry[] = [];
      for (const q of this.questionsStore.pending()) blocking.push(this.questionEntry(q));
      for (const r of this.requests()) blocking.push(this.requestEntry(r, now, names, byId));
      out.push(...sortBlockingEntries(blocking, now));
      for (const o of this.overrides()) {
        const machine = o.worker_id ? names[o.worker_id]?.name : undefined;
        out.push({
          key: `o:${o.id}`,
          kind: 'override',
          ownership: 'waiting_on_you',
          tag: 'P2',
          title: overrideTitle(o, machine, holds.find((h) => h.id === o.hold_id)),
          meta: ['override', 'orchestrator', machine, formatDuration(o.duration_seconds * 1000, { coarse: true }), ago(o.created_at)]
            .filter(Boolean)
            .join(' · '),
          at: o.created_at,
          section: byId[o.task_id || o.target_chat_id || '']?.projectName || NO_PROJECT_SECTION,
          kindLabel: 'override',
          who: 'Orchestrator',
          machine,
          sid: o.sid,
          pending: true,
          sessionId: o.task_id || o.target_chat_id || undefined,
          override: o,
        });
      }
      for (const d of this.deploys()) {
        out.push({
          key: `d:${d.id}`,
          kind: 'deploy',
          ownership: 'waiting_on_you',
          tag: 'P2',
          title: deployTitle(d),
          meta: ['deploy', d.project, d.requester === 'syre' ? undefined : d.requester, ago(d.created_at)]
            .filter(Boolean)
            .join(' · '),
          at: d.created_at,
          section: d.project || NO_PROJECT_SECTION,
          kindLabel: 'deploy',
          who: d.requester === 'syre' ? 'Syre' : d.requester,
          sid: d.sid,
          pending: true,
          deploy: d,
        });
      }
      for (const a of this.runbookApps()) {
        out.push({
          key: `ap:${a.id}`,
          kind: 'runbook',
          ownership: 'waiting_on_you',
          tag: 'P2',
          title: runbookTitle(a),
          meta: ['runbook', a.project, a.requester === 'orchestrator' ? 'orchestrator' : a.requester, ago(a.created_at)]
            .filter(Boolean)
            .join(' · '),
          at: a.created_at,
          section: a.project || NO_PROJECT_SECTION,
          kindLabel: 'runbook',
          who: a.requester === 'orchestrator' ? 'Orchestrator' : a.requester,
          sid: a.sid,
          pending: true,
          runbook: a,
        });
      }
      for (const f of this.prepares()) {
        out.push({
          key: `pr:${f.issue.id}`,
          kind: 'prepare',
          ownership: 'waiting_on_you',
          tag: 'P2',
          title: `Checkout prep failed: ${f.issue.title}`,
          meta: [displayId(f.issue.sid), 'checkout prep', f.machine, ago(f.at)].filter(Boolean).join(' · '),
          at: f.at,
          section: byId[f.task.id]?.projectName || NO_PROJECT_SECTION,
          kindLabel: 'prep',
          who: 'Syre',
          machine: f.machine || undefined,
          sid: f.issue.sid,
          pending: true,
          prepare: f,
        });
      }
      for (const p of this.proposals()) {
        const pending = p.status === 'pending';
        out.push({
          key: `pp:${p.id}`,
          kind: 'policy',
          ownership: pending ? 'waiting_on_you' : 'decided',
          tag: 'P2',
          title: p.summary || `${p.kind} on ${p.target}`,
          meta: ['policy', 'orchestrator', ago(p.created_at)].filter(Boolean).join(' · '),
          at: p.created_at,
          section: NO_PROJECT_SECTION,
          kindLabel: 'policy',
          who: 'Orchestrator',
          sid: p.sid,
          pending,
          policy: p,
        });
      }
      out.push(...waiting);
      for (const r of this.control.shellReminders()) {
        out.push({
          key: `sh:${r.id}`,
          kind: 'shells',
          ownership: 'waiting_on_you',
          tag: 'P3',
          title: r.title,
          meta: shellsMeta(r, r.worker_id ? names[r.worker_id]?.name : undefined, now),
          at: r.created_at,
          section: byId[r.task_id || r.chat_id || '']?.projectName || NO_PROJECT_SECTION,
          kindLabel: 'shells',
          who: 'Syre',
          machine: r.worker_id ? names[r.worker_id]?.name : undefined,
          sid: r.id.replace(':', '-'),
          pending: true,
          sessionId: r.task_id || r.chat_id || undefined,
          shells: r,
        });
      }
      for (const it of this.reviews()) {
        out.push({
          key: `rv:${it.id}`,
          kind: 'review',
          ownership: 'waiting_on_you',
          tag: 'P3',
          title: `Review: ${it.title}`,
          meta: [it.sid, it.agent, it.machine, 'ready'].filter(Boolean).join(' · '),
          at: it.finishedAt || it.updatedAt,
          section: it.projectName || NO_PROJECT_SECTION,
          kindLabel: 'review',
          who: it.agent || 'Agent',
          machine: it.machine || undefined,
          sid: it.sid,
          pending: true,
          sessionId: it.id,
          review: it,
        });
      }
      return out;
    });

    this.count = createMemo(() => this.entries().length);
    this.groupedEntries = createMemo<DecisionListItem[]>(() => groupDecisionEntries(this.entries(), this.isIssue));
    this.autoDecidingEntries = createMemo<DecisionListItem[]>(() =>
      groupDecisionEntries(
        this.entries().filter((e) => e.ownership === 'auto_approving' || e.ownership === 'auto_deciding'),
        this.isIssue,
      ),
    );
    this.autoDecidingCount = createMemo(
      () => this.entries().filter((e) => e.ownership === 'auto_approving' || e.ownership === 'auto_deciding').length,
    );
    this.autoSegmentLabel = createMemo(() => {
      const auto = this.entries().filter((e) => e.ownership === 'auto_approving' || e.ownership === 'auto_deciding');
      return auto.length > 0 && auto.every((e) => e.ownership === 'auto_approving') ? 'Auto-approving' : 'Auto-deciding';
    });
    this.waitingEntries = createMemo<DecisionListItem[]>(() =>
      groupDecisionEntries(
        this.entries().filter((e) => e.ownership === 'waiting_on_you'),
        this.isIssue,
      ),
    );
    this.waitingCount = createMemo(() => this.entries().filter((e) => e.ownership === 'waiting_on_you').length);
    this.recentDecided = createMemo<DecisionEntry[]>(() => {
      const answered = this.questionsStore
        .all()
        .filter((q) => q.status === 'answered')
        .sort((a, b) => {
          const ta = Date.parse(a.answer?.at || a.closed_at || a.updated_at || '') || 0;
          const tb = Date.parse(b.answer?.at || b.closed_at || b.updated_at || '') || 0;
          return tb - ta || a.id.localeCompare(b.id);
        })
        .slice(0, RECENT_DECIDED_LIMIT);
      return answered.map((q) => this.questionEntry(q));
    });
    this.blocking = createMemo(() => this.questions().length + this.requests().length);
    this.empty = createMemo(() => this.count() === 0 && this.holds().length === 0);
    this.hasRecentArrival = createMemo(() => this.questionsStore.recentArrivals().size > 0);
    this.hasEscalated = createMemo(() => this.entries().some((e) => e.escalated));
    this.pillAttention = createMemo<'escalated' | 'arrived' | null>(() =>
      this.hasEscalated() ? 'escalated' : this.hasRecentArrival() ? 'arrived' : null,
    );

    this.isOpen = createMemo(() => this.openKey() !== null || this.questionsStore.panelOpen());

    this.currentKey = createMemo<string | null>(() => {
      const k = this.openKey();
      if (k === NO_ENTRY) return null;
      if (k && !k.startsWith('q:')) return k;
      if (k || this.questionsStore.panelOpen()) {
        const id = this.questionsStore.selectedId();
        if (id) return `q:${id}`;
        return this.entries()[0]?.key ?? null;
      }
      return null;
    });

    this.sections = createMemo<DecisionSection[]>(() => {
      const pending = this.entries();
      const cur = this.currentKey();
      if (cur && !pending.some((e) => e.key === cur)) {
        // The current one was just dealt with: it keeps its place while its receipt shows.
        const e = this.lookup(cur);
        if (e) return sectionDecisions([...pending, e]);
      }
      return sectionDecisions(pending);
    });

    this.queue = createMemo<DecisionEntry[]>(() => this.sections().flatMap((x) => x.entries));

    this.listSections = createMemo(() =>
      sectionDecisions(this.entries()).map((x) => ({
        label: x.label,
        items: groupDecisionEntries(x.entries, this.isIssue),
      })),
    );

    this.confirmBatch = createMemo<QuestionView[]>(() => {
      const now = this.now();
      const out: QuestionView[] = [];
      for (const e of this.queue()) {
        if (e.pending && e.question && inConfirmBatch(e.question, now)) out.push(e.question);
      }
      return out;
    });

    this.current = createMemo<DecisionEntry | null>(() => {
      const k = this.currentKey();
      if (!k) return null;
      const live = this.queue().find((e) => e.key === k) ?? this.lookup(k);
      if (live) return live;
      const last = this.shown();
      return last?.key === k ? { ...last, pending: false, ownership: 'decided' } : null;
    });

    this.position = createMemo(() => {
      const k = this.currentKey();
      const i = this.queue().findIndex((e) => e.key === k);
      return { index: i, total: this.queue().length };
    });
  }

  dispose(): void {
    this.clearTimer();
  }

  private questionEntry(q: QuestionView): DecisionEntry {
    const who = q.orchestrator ? 'orchestrator' : q.agent || 'agent';
    const held = !!q.delegation?.held_at;
    const now = this.now();
    const pending = isPending(q);
    const grace = pending ? graceCountdown(q, now) : null;
    const escalated = pending && questionEscalationReason(q, now, held) !== null;
    const hardStop = !!q.hard_stop && pending;
    const ownership: DecisionOwnership = !pending
      ? 'decided'
      : grace && !hardStop && !isLeftWithUser(q)
        ? q.kind === 'permission'
          ? 'auto_approving'
          : 'auto_deciding'
        : 'waiting_on_you';
    const item = (q.task_id && this.work.byId()[q.task_id]) || (q.chat_id && this.work.byId()[q.chat_id]) || undefined;
    const decidedSummary = !pending
      ? q.answer?.label || q.answer?.text || 'answered'
      : `blocked ${elapsedSince(q.blocked_since, now)}`;
    const hasProposal = hasProposalReview(q);
    const proposalChoice = hasProposal ? proposalChoiceLabel(q.delegation) : undefined;
    const proposalSource = hasProposal
      ? q.delegation?.source === 'recommendation'
        ? 'recommendation'
        : 'orchestrator'
      : undefined;
    const orchEscalated = isOrchestratorEscalated(q);
    const orchEscalationReason = orchEscalated ? orchestratorEscalationReason(q) || undefined : undefined;
    return {
      key: `q:${q.id}`,
      kind: 'question',
      ownership,
      tag: q.kind === 'permission' ? 'ASK' : 'P2',
      title: q.prompt,
      meta: [who, q.chat_sid || q.task_sid, q.machine_name, decidedSummary].filter(Boolean).join(' · '),
      at: pending ? q.blocked_since : q.answer?.at || q.closed_at || q.updated_at || q.blocked_since,
      section: q.observed ? OUTSIDE_SECTION : q.project_name || item?.projectName || NO_PROJECT_SECTION,
      kindLabel: askKindRowLabel(askKind(q)),
      stakes: q.prose_stakes,
      who: askerName(q),
      machine: q.machine_name || undefined,
      sid: q.sid,
      pending,
      sessionId: q.task_id || q.chat_id || undefined,
      questionImpact: q.impact,
      reversibility: q.reversibility,
      blocksCount: q.blocks?.length ?? 0,
      arrived: pending && this.questionsStore.isRecentlyArrived(q.id),
      escalated,
      gracePercent: grace ? grace.percent : undefined,
      graceLabel: grace ? graceCountdownLabel(q, grace) : undefined,
      graceUrgent: grace ? grace.urgent && !held : undefined,
      graceHeld: grace ? held : undefined,
      hardStop,
      hardStopReason: q.hard_stop ? q.hard_stop_reason : undefined,
      proposalChoice: proposalChoice || undefined,
      proposalSource,
      orchestratorEscalated: orchEscalated || undefined,
      orchestratorEscalationReason: orchEscalationReason,
      question: q,
    };
  }

  private requestEntry(
    r: UserRequest,
    now: number,
    names: Record<string, { name?: string } | undefined>,
    byId: Record<string, WorkItem | undefined>,
  ): DecisionEntry {
    const machine = r.machine_name || names[r.worker_id]?.name;
    const who = r.orchestrator ? 'orchestrator' : undefined;
    const pending = r.status === 'open';
    return {
      key: `r:${r.id}`,
      kind: 'request',
      ownership: pending ? 'waiting_on_you' : 'decided',
      tag: 'P2',
      title: r.description,
      meta: ['request', who, r.chat_sid, machine, resourceLabel(r.resource), `blocked ${elapsedSince(r.created_at, now)}`]
        .filter(Boolean)
        .join(' · '),
      at: r.created_at,
      section: byId[r.task_id || r.chat_id || '']?.projectName || NO_PROJECT_SECTION,
      kindLabel: 'request',
      who: r.orchestrator ? 'Orchestrator' : 'Agent',
      machine: machine || undefined,
      sid: r.sid,
      pending,
      sessionId: r.task_id || r.chat_id || undefined,
      impact: requestImpact(r),
      request: r,
    };
  }

  /** The entry for a task or chat (its question, else its request, else its review). */
  entryFor(sessionId: string): DecisionEntry | undefined {
    const list = this.entries().filter((e) => e.sessionId === sessionId);
    return list.find((e) => e.kind === 'question') ?? list.find((e) => e.kind === 'request') ?? list[0];
  }

  /** An entry that is no longer pending (an answered question keeps showing its receipt). */
  private lookup(key: string): DecisionEntry | null {
    if (key.startsWith('q:')) {
      const q = this.questionsStore.question(key.slice(2));
      return q ? this.questionEntry(q) : null;
    }
    return null;
  }

  private remember(key: string | null): void {
    this.shown.set((key && this.entries().find((e) => e.key === key)) || null);
  }

  /** Opens the dialog on an entry (or the first one). */
  private openerEl: HTMLElement | null = null;

  open(key?: string): void {
    if (!this.isOpen() && typeof document !== 'undefined') {
      const active = document.activeElement;
      if (active instanceof HTMLElement && active !== document.body && active !== document.documentElement) {
        this.openerEl = active;
      }
    }
    this.clearTimer();
    this.batchOpen.set(false);
    const target = key ?? this.queue()[0]?.key ?? this.entries()[0]?.key ?? null;
    if (target?.startsWith('q:')) this.questionsStore.open(target.slice(2));
    else this.questionsStore.threadOpen.set(false);
    this.remember(target);
    this.openKey.set(target ?? NO_ENTRY);
  }

  /** Opens the dialog on the "Go ahead on all N confirms" confirmation. */
  openBatch(): void {
    if (!this.isOpen()) this.open();
    this.questionsStore.threadOpen.set(false);
    this.batchOpen.set(true);
  }

  close(): void {
    this.clearTimer();
    this.batchOpen.set(false);
    this.openKey.set(null);
    this.questionsStore.close();
    const opener = this.openerEl;
    this.openerEl = null;
    if (opener && typeof requestAnimationFrame !== 'undefined') {
      requestAnimationFrame(() => {
        if (opener.isConnected) opener.focus({ preventScroll: true });
      });
    }
  }

  /** j/k, arrows: the previous or next entry in the queue. */
  move(delta: number): void {
    const q = this.queue();
    if (q.length === 0) return;
    const i = this.position().index;
    const next = q[i < 0 ? (delta > 0 ? 0 : q.length - 1) : Math.min(q.length - 1, Math.max(0, i + delta))];
    if (next && next.key !== this.currentKey()) this.go(next.key);
  }

  /** Shows an entry. */
  go(key: string): void {
    this.clearTimer();
    this.batchOpen.set(false);
    if (key.startsWith('q:')) this.questionsStore.select(key.slice(2));
    else this.questionsStore.threadOpen.set(false);
    this.remember(key);
    this.openKey.set(key);
  }

  /**
   * The current entry was dealt with (answered, decided, snoozed, acknowledged): after its
   * receipt shows, move to the next pending one in the queue, or to the empty state.
   */
  advance(from = this.currentKey(), delay = ADVANCE_DELAY_MS): void {
    if (!from) return;
    this.clearTimer();
    this.timer = setTimeout(() => {
      this.timer = null;
      if (this.currentKey() !== from || !this.isOpen()) return;
      // An answer still being prepared (a side-conversation summary): wait for its receipt.
      // An open side chat shows the receipt itself: it stays until the user closes it.
      if (this.current()?.question?.answer?.preparing || this.questionsStore.threadOpen()) {
        this.advance(from, delay);
        return;
      }
      const next = nextPendingKey(
        this.queue().map((e) => e.key),
        this.entries().map((e) => e.key),
        from,
      );
      if (next) {
        this.go(next);
        return;
      }
      this.showNothing();
    }, delay);
  }

  /** The dialog stays open on its empty state: nothing is waiting. */
  private showNothing(): void {
    this.questionsStore.select(null);
    this.shown.set(null);
    this.openKey.set(NO_ENTRY);
  }

  /**
   * Leaves the "Go ahead on all N confirms" confirmation: back to the decision the dialog
   * was on, or, when the batch answered it, to the first one still waiting.
   */
  closeBatch(): void {
    this.batchOpen.set(false);
    if (this.current()?.pending) return;
    const next = this.queue().find((e) => e.pending);
    if (next) this.go(next.key);
    else this.showNothing();
  }

  /**
   * "Go ahead on all N confirms": answers each question with its Go ahead option, one
   * after the other through the same path as a click, and says which ones failed.
   */
  async goAheadOnAll(questions: readonly QuestionView[]): Promise<ConfirmBatchResult> {
    const result: ConfirmBatchResult = { sent: [], failed: [] };
    for (const q of questions) {
      const live = this.questionsStore.question(q.id);
      if (!live || !inConfirmBatch(live)) {
        result.failed.push({ question: q, error: 'It was answered or closed meanwhile.' });
        continue;
      }
      if (await this.questionsStore.answer(live, { option_id: GO_AHEAD_OPTION })) {
        result.sent.push(live);
        continue;
      }
      result.failed.push({ question: live, error: this.questionsStore.error() || 'Could not send the answer' });
      this.questionsStore.error.set('');
    }
    return result;
  }

  private clearTimer(): void {
    if (this.timer) clearTimeout(this.timer);
    this.timer = null;
  }

  // --- actions on non-question entries ---------------------------------------------------

  /** Dismisses a veto the agent never acknowledged (it leaves Decisions). */
  dismissVeto(v: Veto): Promise<boolean> {
    return this.control.dismissVeto(v);
  }

  /** Approves or denies a deploy awaiting approval (a REST call from this session). */
  decideDeploy(d: DeployView, decision: 'approve' | 'deny', note?: string): Promise<boolean> {
    return this.deployStore.decide(d, decision, note);
  }

  /** Approves or denies an override request; the orchestrator is told either way. */
  decideOverride(o: OverrideRequest, decision: 'approve' | 'deny', note?: string): Promise<boolean> {
    return this.control.decideOverride(o, decision, note?.trim() || undefined);
  }
}
