import { createMemo, type Accessor } from 'solid-js';
import {
  type QuestionAdoptReplyResult,
  type QuestionAnswerRequest,
  type QuestionView,
  isPending,
  isSilentAutopilot,
} from '../models/question.models';
import type { ApiClientService } from '../services/api-client.service';
import { BusyKeys } from '../../shared/busy-keys';
import { LocalWrites } from './local-writes';
import { writableSignal } from './orchestrator.store';
import {
  type QuestionGroup,
  groupQuestions,
  isQuestionDismissible,
  moveIndex,
  sortQuestions,
} from './questions-logic';

/** How long a newly arrived question keeps its arrival attention highlight. */
export const ARRIVAL_ATTENTION_MS = 3_200;

/**
 * The fleet-wide question queue (PRD §5.8b): every open question, sorted by blocking
 * impact then age, grouped by issue/chat. Loaded over REST and kept current by
 * fleet.update frames of kind "question". Nothing leaves the queue until it is answered
 * (or the agent no longer needs it); answered questions stay a while so their receipt
 * ("Sent … with a summary of your side conversation") can show.
 */
export class QuestionsStore {
  /** Every question known to this page, by id. */
  readonly byId = writableSignal<Record<string, QuestionView>>({});
  /** The question shown in the panel. */
  readonly selectedId = writableSignal<string | null>(null);
  /** The Questions panel is open. */
  readonly panelOpen = writableSignal(false);
  /** The side conversation of the selected question is shown. */
  readonly threadOpen = writableSignal(false);
  readonly error = writableSignal('');
  /** Question ids with an action in flight. */
  readonly busy = new BusyKeys();
  /** Clock for "blocked 12m" labels (ticks while the panel is open). */
  readonly now = writableSignal(Date.now());

  readonly all: Accessor<QuestionView[]>;
  readonly pending: Accessor<QuestionView[]>;
  readonly pendingCount: Accessor<number>;
  /** Pending questions plus ones answered from this page (for their receipts). */
  readonly visible: Accessor<QuestionView[]>;
  readonly groups: Accessor<QuestionGroup[]>;
  readonly selected: Accessor<QuestionView | null>;

  /**
   * The last question the user dealt with here (answered, handed to the orchestrator or
   * snoozed): the Decisions dialog moves on to the next item.
   */
  readonly acted = writableSignal<{ id: string; at: number } | null>(null);

  /** Ids answered (or delegated) from this page; kept visible with their receipt. */
  private readonly recent = writableSignal<Set<string>>(new Set());
  /** Question ids that just arrived and should display the brief attention pulse/jiggle. */
  readonly recentArrivals = writableSignal<ReadonlySet<string>>(new Set());
  /** The question the panel was opened on (a chat card, a link), if any. */
  readonly openedOn = writableSignal<string | null>(null);

  private readonly arrivalTimers = new Map<string, ReturnType<typeof setTimeout>>();
  private timer: ReturnType<typeof setInterval> | null = null;
  private latestById: Record<string, QuestionView> = {};
  private latestPanelOpen = false;
  private readonly busyIds = new Set<string>();
  /** Pushes by question id, so a load in flight does not drop a question that arrived meanwhile. */
  private readonly writes = new LocalWrites();

  constructor(private readonly api: ApiClientService) {
    this.all = createMemo(() => sortQuestions(Object.values(this.byId()), this.now()));
    this.pending = createMemo(() => this.all().filter((q) => isPending(q) && !isSilentAutopilot(q)));
    this.pendingCount = createMemo(() => this.pending().length);
    this.visible = createMemo(() =>
      this.all().filter((q) => (isPending(q) && !isSilentAutopilot(q)) || this.recent().has(q.id)),
    );
    this.groups = createMemo<QuestionGroup[]>(() => groupQuestions(this.visible()));
    this.selected = createMemo(() => {
      const id = this.selectedId();
      return (id && this.byId()[id]) || null;
    });
  }

  dispose(): void {
    this.stopClock();
    for (const t of this.arrivalTimers.values()) clearTimeout(t);
    this.arrivalTimers.clear();
  }

  question(id: string | undefined | null): QuestionView | null {
    return (id && this.byId()[id]) || null;
  }

  isRecentlyArrived(id: string): boolean {
    return this.recentArrivals().has(id);
  }

  isGraceHeld(id: string): boolean {
    return !!this.byId()[id]?.delegation?.held_at;
  }

  /** Pauses or resumes the hub-side delivery countdown timer for a question. */
  async toggleGraceHold(id: string): Promise<boolean> {
    const q = this.latestById[id] ?? this.byId()[id];
    if (!q) return false;
    if (q.delegation?.held_at) {
      return this.run(id, 'Could not resume the countdown', () => this.api.resumeQuestion(id));
    }
    return this.run(id, 'Could not hold the countdown', () => this.api.holdQuestion(id));
  }

  /** Marks a question as newly arrived for ARRIVAL_ATTENTION_MS to drive card/pill animations. */
  markArrived(id: string): void {
    if (!id) return;
    const prev = this.arrivalTimers.get(id);
    if (prev) clearTimeout(prev);
    this.recentArrivals.update((s) => {
      const next = new Set(s);
      next.add(id);
      return next;
    });
    const t = setTimeout(() => {
      this.arrivalTimers.delete(id);
      this.recentArrivals.update((s) => {
        if (!s.has(id)) return s;
        const next = new Set(s);
        next.delete(id);
        return next;
      });
    }, ARRIVAL_ATTENTION_MS);
    this.arrivalTimers.set(id, t);
  }

  private clearArrival(id: string): void {
    const t = this.arrivalTimers.get(id);
    if (t) {
      clearTimeout(t);
      this.arrivalTimers.delete(id);
    }
    this.recentArrivals.update((s) => {
      if (!s.has(id)) return s;
      const next = new Set(s);
      next.delete(id);
      return next;
    });
  }

  async load(): Promise<void> {
    try {
      const mark = this.writes.mark();
      const res = await this.api.listQuestions();
      const fresh = this.writes.since(mark);
      const next: Record<string, QuestionView> = {};
      const currentById = this.latestById;
      const recent = this.recent();
      const selected = this.selectedId();
      // Keep closed questions answered from this page (their receipt), the selection, and
      // questions pushed while the list was in flight.
      for (const [id, q] of Object.entries(currentById)) {
        if (recent.has(id) || id === selected || fresh(id)) next[id] = q;
      }
      for (const q of res.questions ?? []) {
        // A push that arrived while the request was in flight may be newer.
        const cur = currentById[q.id];
        next[q.id] = cur && (fresh(q.id) || Date.parse(cur.updated_at) > Date.parse(q.updated_at)) ? cur : normalize(q);
      }
      this.latestById = next;
      this.byId.set(next);
      this.syncClock();
      this.error.set('');
    } catch (err) {
      this.error.set(errText(err, 'Could not load questions'));
    }
  }

  /** A question pushed by the hub (fleet.update kind "question"). */
  apply(q: QuestionView | undefined | null): void {
    if (!q?.id) return;
    const prev = this.latestById[q.id];
    const normalized = normalize(q);
    this.writes.touch(q.id);
    this.latestById = { ...this.latestById, [q.id]: normalized };
    this.byId.set(this.latestById);
    if (isPending(normalized) && !isSilentAutopilot(normalized)) {
      if (!prev || !isPending(prev) || normalized.ask_count > prev.ask_count) {
        this.markArrived(normalized.id);
      }
      this.syncClock();
    } else {
      this.clearArrival(normalized.id);
      this.syncClock();
    }
  }

  // --- panel and selection ---

  open(id?: string): void {
    this.openedOn.set(id ?? null);
    this.latestPanelOpen = true;
    this.panelOpen.set(true);
    this.startClock();
    if (id) this.select(id);
    else if (!this.selected() || !isPending(this.selected()!)) this.selectedId.set(this.pending()[0]?.id ?? null);
    void this.load();
  }

  close(): void {
    this.latestPanelOpen = false;
    this.panelOpen.set(false);
    this.threadOpen.set(false);
    this.syncClock();
  }

  select(id: string | null): void {
    if (id !== this.selectedId()) {
      const q = id ? (this.latestById[id] ?? this.byId()[id]) : null;
      this.threadOpen.set(!!(q?.thread && !q.thread.discarded));
    }
    this.selectedId.set(id);
  }

  /** j/k: move the selection through the visible queue. */
  move(delta: number): void {
    const sel = this.selected();
    if (sel && !isPending(sel) && this.pending().length) {
      // From a just-answered question (its receipt sorts last), go back to the queue.
      const p = this.pending();
      this.select(delta > 0 ? p[0].id : p[p.length - 1].id);
      return;
    }
    const list = this.visible();
    const cur = list.findIndex((q) => q.id === this.selectedId());
    const i = moveIndex(cur, delta, list.length);
    this.select(i >= 0 ? list[i].id : null);
  }

  // --- actions ---

  private async run(id: string, fallback: string, fn: () => Promise<QuestionView>): Promise<boolean> {
    if (this.busyIds.has(id)) return false;
    this.busyIds.add(id);
    this.busy.add(id);
    this.error.set('');
    try {
      this.apply(await fn());
      return true;
    } catch (err) {
      this.error.set(errText(err, fallback));
      return false;
    } finally {
      this.busyIds.delete(id);
      this.busy.remove(id);
    }
  }

  async answer(q: QuestionView, req: QuestionAnswerRequest): Promise<boolean> {
    const ok = await this.run(q.id, 'Could not send the answer', () => this.api.answerQuestion(q.id, req));
    if (ok) {
      this.recent.update((s) => new Set(s).add(q.id));
      this.acted.set({ id: q.id, at: Date.now() });
    }
    return ok;
  }

  async revert(q: QuestionView, req: QuestionAnswerRequest): Promise<boolean> {
    const ok = await this.run(q.id, 'Could not revert to the decision checkpoint', () => this.api.revertQuestion(q.id, req));
    if (ok) {
      this.recent.update((s) => new Set(s).add(q.id));
      this.acted.set({ id: q.id, at: Date.now() });
    }
    return ok;
  }

  /** Picks option `index` (0-based) of a question (keyboard 1–9). */
  pick(q: QuestionView, index: number): Promise<boolean> {
    const o = q.options?.[index];
    if (!o || !this.canAnswer(q)) return Promise.resolve(false);
    return this.answer(q, { option_id: o.id });
  }

  async ask(q: QuestionView, text: string): Promise<boolean> {
    const t = text.trim();
    if (!t) return false;
    this.threadOpen.set(true);
    return this.run(q.id, 'Could not ask the question', () => this.api.askAboutQuestion(q.id, t));
  }

  async delegate(q: QuestionView): Promise<boolean> {
    const ok = await this.run(q.id, 'Could not hand the question to the orchestrator', () => this.api.delegateQuestion(q.id));
    if (ok) {
      this.recent.update((s) => new Set(s).add(q.id));
      this.acted.set({ id: q.id, at: Date.now() });
    }
    return ok;
  }

  async accept(q: QuestionView): Promise<boolean> {
    const ok = await this.run(q.id, 'Could not accept the proposed answer', () => this.api.acceptQuestion(q.id));
    if (ok) {
      this.recent.update((s) => new Set(s).add(q.id));
      this.acted.set({ id: q.id, at: Date.now() });
    }
    return ok;
  }

  async snooze(q: QuestionView, minutes: number): Promise<boolean> {
    const ok = await this.run(q.id, 'Could not snooze the question', () => this.api.snoozeQuestion(q.id, minutes));
    if (ok && minutes > 0) this.acted.set({ id: q.id, at: Date.now() });
    return ok;
  }

  async dismiss(q: QuestionView): Promise<boolean> {
    const ok = await this.run(q.id, 'Could not dismiss the question', () => this.api.dismissQuestion(q.id));
    if (ok) {
      this.recent.update((s) => new Set(s).add(q.id));
      this.acted.set({ id: q.id, at: Date.now() });
    }
    return ok;
  }

  /**
   * Adopts an observed session into a managed chat and sends the answer (one of the
   * question's options, typed text, or both) as the user's reply.
   * Returns the server result: the answered `question`, or the `adopt` conflict of a 409
   * when the external CLI is busy or cannot be stopped. Null when it failed otherwise (the
   * question closed meanwhile, its machine is offline, another adoption is running), with
   * the reason in `error`.
   */
  async adoptReply(
    q: QuestionView,
    answer: { optionId?: string; text?: string },
    forceStop = false,
  ): Promise<QuestionAdoptReplyResult | null> {
    const trimmed = answer.text?.trim() ?? '';
    if ((!trimmed && !answer.optionId) || this.busyIds.has(q.id)) return null;
    this.busyIds.add(q.id);
    this.busy.add(q.id);
    this.error.set('');
    try {
      const res = await this.api.adoptReplyQuestion(q.id, {
        option_id: answer.optionId,
        text: trimmed || undefined,
        force_stop: forceStop || undefined,
      });
      if (res.question) {
        this.apply(res.question);
        this.recent.update((s) => new Set(s).add(q.id));
        this.acted.set({ id: q.id, at: Date.now() });
        return res;
      }
      if (res.adopt) return res;
      this.error.set(res.error || 'Could not adopt session and send reply');
      return null;
    } catch (err) {
      this.error.set(errText(err, 'Could not adopt session and send reply'));
      return null;
    } finally {
      this.busyIds.delete(q.id);
      this.busy.remove(q.id);
    }
  }

  /** Answers multiple questions with the same reply (matching option labels for option-only questions). */
  async answerMany(questions: readonly QuestionView[], text: string): Promise<number> {
    const trimmed = text.trim();
    if (!trimmed) return 0;
    const tasks = questions
      .filter((q) => this.canAnswer(q))
      .map((q) => {
        if (!q.allow_text && q.options?.length) {
          const match = q.options.find((o) => o.label.toLowerCase() === trimmed.toLowerCase());
          if (!match) return Promise.resolve(false);
          return this.answer(q, { option_id: match.id });
        }
        return this.answer(q, { text: trimmed });
      });
    const results = await Promise.all(tasks);
    return results.filter(Boolean).length;
  }

  /** Dismisses every dismissible question in the list without messaging the agents. */
  async dismissMany(questions: readonly QuestionView[]): Promise<number> {
    const results = await Promise.all(questions.filter((q) => isQuestionDismissible(q)).map((q) => this.dismiss(q)));
    return results.filter(Boolean).length;
  }

  /** Whether the user can (still) answer directly: pending managed question, or an auto/orchestrator answer to override. */
  canAnswer(q: QuestionView): boolean {
    if (q.observed) return false;
    if (isPending(q)) return true;
    if (q.status !== 'answered' || !q.answer) return false;
    const actor = q.answer.by?.actor;
    return actor === 'orchestrator' || actor === 'system' || !!q.delegation?.auto;
  }

  private hasActiveGrace(): boolean {
    return Object.values(this.latestById).some(
      (q) =>
        isPending(q) &&
        !isSilentAutopilot(q) &&
        q.delegation?.state === 'decided' &&
        !!q.delegation.deliver_at &&
        !q.delegation.held_at,
    );
  }

  private syncClock(): void {
    if (this.latestPanelOpen || this.hasActiveGrace()) {
      this.startClock();
    } else {
      this.stopClock();
    }
  }

  private startClock(): void {
    if (typeof setInterval === 'undefined') return;
    this.now.set(Date.now());
    if (this.timer) return;
    this.timer = setInterval(() => {
      this.now.set(Date.now());
      if (!this.latestPanelOpen && !this.hasActiveGrace()) {
        this.stopClock();
      }
    }, 1_000);
  }

  private stopClock(): void {
    if (this.timer) clearInterval(this.timer);
    this.timer = null;
  }
}

function normalize(q: QuestionView): QuestionView {
  return { ...q, options: q.options ?? [], refs: q.refs ?? [], blocks: q.blocks ?? [], messages: q.messages ?? [] };
}

function errText(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}
