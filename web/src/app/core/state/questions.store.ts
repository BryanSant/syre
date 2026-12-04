import { DestroyRef, Injectable, computed, inject, signal } from '@angular/core';
import { QuestionAnswerRequest, QuestionView, isPending, isSilentAutopilot } from '../models/question.models';
import { ApiClientService } from '../services/api-client.service';
import { QuestionGroup, groupQuestions, isQuestionDismissible, moveIndex, sortQuestions } from './questions-logic';

/** How long a newly arrived question keeps its arrival attention highlight. */
export const ARRIVAL_ATTENTION_MS = 3_200;

/**
 * The fleet-wide question queue (PRD §5.8b): every open question, sorted by blocking
 * impact then age, grouped by ticket/chat. Loaded over REST and kept current by
 * fleet.update frames of kind "question". Nothing leaves the queue until it is answered
 * (or the agent no longer needs it); answered questions stay a while so their receipt
 * ("Sent … with a summary of your side conversation") can show.
 */
@Injectable({ providedIn: 'root' })
export class QuestionsStore {
  private readonly api = inject(ApiClientService);

  /** Every question known to this page, by id. */
  readonly byId = signal<Record<string, QuestionView>>({});
  /** The question shown in the panel. */
  readonly selectedId = signal<string | null>(null);
  /** The Questions panel is open. */
  readonly panelOpen = signal(false);
  /** The side conversation of the selected question is shown. */
  readonly threadOpen = signal(false);
  readonly error = signal('');
  /** Question ids with an action in flight. */
  readonly busy = signal<Record<string, boolean>>({});
  /** Clock for "blocked 12m" labels (ticks while the panel is open). */
  readonly now = signal(Date.now());

  readonly all = computed(() => sortQuestions(Object.values(this.byId()), this.now()));
  readonly pending = computed(() => this.all().filter((q) => isPending(q) && !isSilentAutopilot(q)));
  readonly pendingCount = computed(() => this.pending().length);
  /** Pending questions plus ones answered from this page (for their receipts). */
  readonly visible = computed(() => this.all().filter((q) => (isPending(q) && !isSilentAutopilot(q)) || this.recent().has(q.id)));
  readonly groups = computed<QuestionGroup[]>(() => groupQuestions(this.visible()));
  readonly selected = computed(() => {
    const id = this.selectedId();
    return (id && this.byId()[id]) || null;
  });

  /**
   * The last question the user dealt with here (answered, handed to the orchestrator or
   * snoozed): the Decisions dialog moves on to the next item.
   */
  readonly acted = signal<{ id: string; at: number } | null>(null);

  /** Ids answered (or delegated) from this page; kept visible with their receipt. */
  private readonly recent = signal<Set<string>>(new Set());
  /** Question ids that just arrived and should display the brief attention pulse/jiggle. */
  readonly recentArrivals = signal<ReadonlySet<string>>(new Set());
  private readonly arrivalTimers = new Map<string, ReturnType<typeof setTimeout>>();
  private timer: ReturnType<typeof setInterval> | null = null;

  constructor() {
    inject(DestroyRef).onDestroy(() => {
      this.stopClock();
      for (const t of this.arrivalTimers.values()) clearTimeout(t);
      this.arrivalTimers.clear();
    });
  }

  question(id: string | undefined | null): QuestionView | null {
    return (id && this.byId()[id]) || null;
  }

  isBusy(id: string): boolean {
    return !!this.busy()[id];
  }

  isRecentlyArrived(id: string): boolean {
    return this.recentArrivals().has(id);
  }

  isGraceHeld(id: string): boolean {
    return !!this.byId()[id]?.delegation?.held_at;
  }

  /** Pauses or resumes the hub-side delivery countdown timer for a question. */
  async toggleGraceHold(id: string): Promise<boolean> {
    const q = this.byId()[id];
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
    if (this.recentArrivals().has(id)) {
      this.recentArrivals.update((s) => {
        const next = new Set(s);
        next.delete(id);
        return next;
      });
    }
  }

  async load(): Promise<void> {
    try {
      const res = await this.api.listQuestions();
      const next: Record<string, QuestionView> = {};
      // Keep closed questions answered from this page (their receipt) and the selection.
      for (const [id, q] of Object.entries(this.byId())) {
        if (this.recent().has(id) || id === this.selectedId()) next[id] = q;
      }
      for (const q of res.questions ?? []) {
        // A push that arrived while the request was in flight may be newer.
        const cur = this.byId()[q.id];
        next[q.id] = cur && Date.parse(cur.updated_at) > Date.parse(q.updated_at) ? cur : normalize(q);
      }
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
    const prev = this.byId()[q.id];
    const normalized = normalize(q);
    this.byId.update((m) => ({ ...m, [q.id]: normalized }));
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

  /** The question the panel was opened on (a chat card, a link), if any. */
  readonly openedOn = signal<string | null>(null);

  open(id?: string): void {
    this.openedOn.set(id ?? null);
    this.panelOpen.set(true);
    this.startClock();
    if (id) this.select(id);
    else if (!this.selected() || !isPending(this.selected()!)) this.selectedId.set(this.pending()[0]?.id ?? null);
    void this.load();
  }

  close(): void {
    this.panelOpen.set(false);
    this.threadOpen.set(false);
    this.syncClock();
  }

  select(id: string | null): void {
    if (id !== this.selectedId()) this.threadOpen.set(!!(id && this.byId()[id]?.thread && !this.byId()[id]?.thread?.discarded));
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
    if (this.isBusy(id)) return false;
    this.busy.update((b) => ({ ...b, [id]: true }));
    this.error.set('');
    try {
      this.apply(await fn());
      return true;
    } catch (err) {
      this.error.set(errText(err, fallback));
      return false;
    } finally {
      this.busy.update((b) => {
        const next = { ...b };
        delete next[id];
        return next;
      });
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

  /** Whether the user can (still) answer: pending, or an auto/orchestrator answer to override. */
  canAnswer(q: QuestionView): boolean {
    if (isPending(q)) return true;
    if (q.status !== 'answered' || !q.answer) return false;
    const actor = q.answer.by?.actor;
    return actor === 'orchestrator' || actor === 'system' || !!q.delegation?.auto;
  }

  private hasActiveGrace(): boolean {
    return this.pending().some((q) => q.delegation?.state === 'decided' && !!q.delegation.deliver_at && !q.delegation.held_at);
  }

  private syncClock(): void {
    if (this.panelOpen() || this.hasActiveGrace()) {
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
      if (!this.panelOpen() && !this.hasActiveGrace()) {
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
