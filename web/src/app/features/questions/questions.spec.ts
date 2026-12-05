import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { QuestionView } from '../../core/models/question.models';
import { ApiClientService } from '../../core/services/api-client.service';
import {
  DEADLINE_ESCALATION_MS,
  DEFAULT_GRACE_WINDOW_MS,
  extractTicketSids,
  normalizeTicketRef,
  formatSince,
  graceCountdown,
  graceCountdownLabel,
  groupQuestions,
  moveIndex,
  questionEscalationReason,
  queueKey,
  sentMessage,
  sortQuestions,
} from '../../core/state/questions-logic';
import { DecisionsStore, groupDecisionEntries } from '../../core/state/decisions.store';
import { QuestionsStore } from '../../core/state/questions.store';
import { TicketStore } from '../../core/state/ticket.store';
import { Ticket } from '../../core/models/syre.models';
import { PermissionCardComponent } from './permission-card.component';
import { QuestionCardComponent } from './question-card.component';
import { DecisionsDialogComponent } from '../decisions/decisions-dialog.component';
import { DecisionGroupComponent } from '../decisions/decision-group.component';
import { DecisionItemComponent } from '../decisions/decision-item.component';
import { DecisionsRailComponent } from '../../views/work/decisions-rail.component';
import { SideConversationComponent } from './side-conversation.component';

const NOW = Date.parse('2026-11-23T12:00:00Z');

/** Known tickets, so Syre issue IDs mentioned in question text group cards. */
function seedTickets(...sids: string[]): void {
  const tickets = TestBed.inject(TicketStore);
  for (const sid of sids) {
    tickets.upsert({ id: `id-${sid}`, sid, slug: 'grouping', project_id: 'p1', kind: 'feature', title: sid, acceptance: [], labels: [], priority: 'P2', status: 'ready', created_at: '', updated_at: '' } as Ticket);
  }
}

function q(over: Partial<QuestionView> & { id: string }): QuestionView {
  return {
    sid: `q${over.id}`,
    chat_id: 'c1',
    kind: 'question',
    source: 'ask_user',
    prompt: `Question ${over.id}?`,
    allow_text: true,
    status: 'open',
    blocked_since: new Date(NOW - 60_000).toISOString(),
    ask_count: 1,
    created_at: new Date(NOW - 60_000).toISOString(),
    updated_at: new Date(NOW - 60_000).toISOString(),
    messages: [],
    options: [
      { id: 'option_1', label: 'Yes', consequence: 'Closes today', recommended: true },
      { id: 'option_2', label: 'No, keep the strict exit criteria', consequence: 'Stays open' },
    ],
    rationale: 'The e2e covers it',
    ...over,
  };
}

async function settle(fixture: { detectChanges(): void; whenStable(): Promise<unknown> }): Promise<void> {
  fixture.detectChanges();
  await fixture.whenStable();
  await new Promise((r) => setTimeout(r, 0));
  fixture.detectChanges();
}

function byTestId(root: HTMLElement, id: string): HTMLElement | null {
  return root.querySelector(`[data-testid="${id}"]`);
}

describe('questions logic', () => {
  it('ranks pending questions deterministically across all four tiers; snoozed and closed last', () => {
    const iso = (deltaMs: number) => new Date(NOW + deltaMs).toISOString();
    const list = [
      // Closed (bucket 2): newest updated_at first
      q({ id: 'closed-old', status: 'answered', impact: 'high', blocks: ['i1', 'i2', 'i3'], updated_at: iso(-10 * 60_000) }),
      q({ id: 'closed-new', status: 'answered', updated_at: iso(-60_000) }),
      // Snoozed (bucket 1): after all active pending items even with countdown + blocks + high impact
      q({
        id: 'snoozed',
        impact: 'high',
        reversibility: 'hard_to_reverse',
        blocks: ['i1', 'i2', 'i3', 'i4'],
        snoozed_until: iso(60_000),
        delegation: { state: 'decided', requested_at: iso(-60_000), requested_by: { actor: 'system' }, deliver_at: iso(10_000) },
      }),
      // Tier 4: wait age (oldest first, created_at fallback when blocked_since is empty)
      q({ id: 'low-young', impact: 'low', blocked_since: iso(-2 * 60_000) }),
      q({ id: 'low-old-created', impact: 'low', blocked_since: '', created_at: iso(-20 * 60_000) }),
      // Tier 3: impact (high > medium/empty > low) and reversibility (hard_to_reverse > reversible)
      q({ id: 'med-rev', impact: 'medium', reversibility: 'reversible', blocked_since: iso(-5 * 60_000) }),
      q({ id: 'med-default-older', blocked_since: iso(-10 * 60_000) }),
      q({ id: 'med-hard', impact: 'medium', reversibility: 'hard_to_reverse', blocked_since: iso(-5 * 60_000) }),
      q({ id: 'high-rev', impact: 'high', reversibility: 'reversible', blocked_since: iso(-5 * 60_000) }),
      q({ id: 'high-hard', impact: 'high', reversibility: 'hard_to_reverse', blocked_since: iso(-5 * 60_000) }),
      // Held countdown and hard_stop do NOT win Tier 1
      q({
        id: 'held-timer',
        blocked_since: iso(-60_000),
        delegation: {
          state: 'decided',
          requested_at: iso(-60_000),
          requested_by: { actor: 'system' },
          deliver_at: iso(5_000),
          held_at: iso(-10_000),
          held_remaining_ms: 5_000,
        },
      }),
      q({
        id: 'hard-stop',
        hard_stop: true,
        blocked_since: iso(-3 * 60_000),
        delegation: { state: 'decided', requested_at: iso(-60_000), requested_by: { actor: 'system' }, deliver_at: iso(5_000) },
      }),
      // Tier 2: downstream blast radius (blocks.length descending)
      q({ id: 'blocks-1', impact: 'low', blocks: ['i1'] }),
      q({ id: 'blocks-3', impact: 'low', blocks: ['i1', 'i2', 'i3'] }),
      // Tier 1: active unheld auto-action countdowns (soonest expiry first)
      q({
        id: 'countdown-90s',
        impact: 'low',
        delegation: { state: 'decided', requested_at: iso(-10_000), requested_by: { actor: 'system' }, deliver_at: iso(90_000) },
      }),
      q({
        id: 'countdown-20s',
        impact: 'low',
        delegation: { state: 'decided', requested_at: iso(-10_000), requested_by: { actor: 'system' }, deliver_at: iso(20_000) },
      }),
    ];
    expect(sortQuestions(list, NOW).map((x) => x.id)).toEqual([
      'countdown-20s',
      'countdown-90s',
      'blocks-3',
      'blocks-1',
      'high-hard',
      'high-rev',
      'med-hard',
      'med-default-older',
      'med-rev',
      'hard-stop',
      'held-timer',
      'low-old-created',
      'low-young',
      'snoozed',
      'closed-new',
      'closed-old',
    ]);
  });

  it('groups by ticket in queue order', () => {
    const sorted = [
      q({ id: 'a', group_key: 'ticket:SYR-2Q0CH', group_label: 'SYR-2Q0CH Questions and steering' }),
      q({ id: 'b', group_key: 'chat:c2', chat_title: 'Fix e2e' }),
      q({ id: 'c', group_key: 'ticket:SYR-2Q0CH' }),
    ];
    const groups = groupQuestions(sorted);
    expect(groups.map((g) => [g.label, g.items.map((x) => x.id)])).toEqual([
      ['SYR-2Q0CH Questions and steering', ['a', 'c']],
      ['Fix e2e', ['b']],
    ]);
  });

  it('maps queue keys and ignores modifiers', () => {
    expect(queueKey({ key: 'j', metaKey: false, ctrlKey: false, altKey: false })).toEqual({ kind: 'move', delta: 1 });
    expect(queueKey({ key: 'k', metaKey: false, ctrlKey: false, altKey: false })).toEqual({ kind: 'move', delta: -1 });
    expect(queueKey({ key: '3', metaKey: false, ctrlKey: false, altKey: false })).toEqual({ kind: 'pick', index: 2 });
    expect(queueKey({ key: '?', metaKey: false, ctrlKey: false, altKey: false })).toEqual({ kind: 'ask' });
    expect(queueKey({ key: 'o', metaKey: false, ctrlKey: false, altKey: false })).toEqual({ kind: 'delegate' });
    expect(queueKey({ key: 'j', metaKey: true, ctrlKey: false, altKey: false })).toBeNull();
    expect(queueKey({ key: '0', metaKey: false, ctrlKey: false, altKey: false })).toBeNull();
    expect(moveIndex(-1, 1, 3)).toBe(0);
    expect(moveIndex(2, 1, 3)).toBe(2);
    expect(moveIndex(0, -1, 3)).toBe(0);
  });

  it('formats blocked time and receipts', () => {
    expect(formatSince(new Date(NOW - 45_000).toISOString(), NOW)).toBe('45s');
    expect(formatSince(new Date(NOW - 12 * 60_000).toISOString(), NOW)).toBe('12m');
    expect(formatSince(new Date(NOW - 125 * 60_000).toISOString(), NOW)).toBe('2h 5m');
    const at = new Date(NOW).toISOString();
    expect(sentMessage(q({ id: 'a', status: 'answered', answer: { label: 'Yes', summary: 's', by: { actor: 'user' }, at, delivered_at: at, delivery: 'tool' } }))).toBe(
      'Sent “Yes” with a summary of your side conversation',
    );
    expect(sentMessage(q({ id: 'a', status: 'answered', answer: { text: 'Friday', by: { actor: 'user' }, at, delivered_at: at, delivery: 'note' } }))).toBe(
      'Sent “Friday” (as a note before its next turn)',
    );
    expect(sentMessage(q({ id: 'a', status: 'answered', answer: { label: 'Yes', by: { actor: 'user' }, at, preparing: true } }))).toContain('writing a summary');
  });
});

describe('questions UI', () => {
  let api: Record<string, ReturnType<typeof vi.fn>>;
  let store: QuestionsStore;

  beforeEach(() => {
    api = {
      listQuestions: vi.fn(async () => ({ questions: store.pending() })),
      answerQuestion: vi.fn(async (id: string, body: { option_id?: string; text?: string }) => {
        const cur = store.question(id)!;
        const opt = cur.options?.find((o) => o.id === body.option_id);
        return { ...cur, status: 'answered', answer: { option_id: body.option_id, label: opt?.label, text: body.text, by: { actor: 'user' }, at: new Date().toISOString(), delivered_at: new Date().toISOString(), delivery: 'tool' } };
      }),
      askAboutQuestion: vi.fn(async (id: string, text: string) => {
        const cur = store.question(id)!;
        return { ...cur, thread: { chat_id: 'fork', answerer: 'fork', status: 'working', started_at: '' }, messages: [{ question_id: id, seq: 1, role: 'user', text, created_at: '' }] };
      }),
      delegateQuestion: vi.fn(async (id: string) => ({ ...store.question(id)!, status: 'delegated', delegation: { state: 'pending', requested_at: '', requested_by: { actor: 'user' } } })),
      acceptQuestion: vi.fn(async (id: string) => {
        const cur = store.question(id)!;
        const d = cur.delegation!;
        const { deliver_at: _da, held_at: _ha, held_remaining_ms: _hr, ...rest } = d;
        const nowIso = new Date(store.now()).toISOString();
        return {
          ...cur,
          status: 'answered' as const,
          delegation: { ...rest, state: 'delivered' as const },
          answer: {
            option_id: d.option_id,
            label: d.label,
            text: d.text,
            by: { actor: 'user' },
            at: nowIso,
            delivered_at: nowIso,
            delivery: 'tool' as const,
          },
        };
      }),
      holdQuestion: vi.fn(async (id: string) => {
        const cur = store.question(id)!;
        const d = cur.delegation!;
        const remMs = d.deliver_at ? Math.max(0, Date.parse(d.deliver_at) - store.now()) : 0;
        return {
          ...cur,
          delegation: { ...d, held_at: new Date(store.now()).toISOString(), held_remaining_ms: remMs },
        };
      }),
      resumeQuestion: vi.fn(async (id: string) => {
        const cur = store.question(id)!;
        const d = cur.delegation!;
        const remMs = d.held_remaining_ms ?? 0;
        const { held_at: _h, held_remaining_ms: _r, ...rest } = d;
        return {
          ...cur,
          delegation: { ...rest, deliver_at: new Date(store.now() + remMs).toISOString() },
        };
      }),
      snoozeQuestion: vi.fn(async (id: string) => store.question(id)!),
      dismissQuestion: vi.fn(async (id: string) => ({ ...store.question(id)!, status: 'dismissed' as const })),
    };
    TestBed.configureTestingModule({ providers: [{ provide: ApiClientService, useValue: api }] });
    store = TestBed.inject(QuestionsStore);
  });

  afterEach(() => {
    store.close();
    TestBed.resetTestingModule();
  });

  it('store applies hub updates, keeps answered ones with their receipt, and counts pending', async () => {
    store.apply(q({ id: 'a' }));
    store.apply(q({ id: 'b', impact: 'high' }));
    expect(store.pendingCount()).toBe(2);
    expect(store.pending()[0].id).toBe('b');
    await store.answer(store.question('a')!, { option_id: 'option_2' });
    expect(api['answerQuestion']).toHaveBeenCalledWith('a', { option_id: 'option_2' });
    expect(store.pendingCount()).toBe(1);
    expect(store.visible().map((x) => x.id)).toContain('a'); // receipt stays
    store.apply({ ...store.question('b')!, status: 'expired' });
    expect(store.pendingCount()).toBe(0);
  });

  it('a snoozed question woken by the hub (new activity) returns to the front without a reload', () => {
    const later = new Date(Date.now() + 60 * 60_000).toISOString();
    store.apply(q({ id: 'a', impact: 'low' }));
    store.apply(q({ id: 'b', impact: 'high', snoozed_until: later }));
    expect(store.pending().map((x) => x.id)).toEqual(['a', 'b']);
    // The hub's fleet update for the woken question carries no snoozed_until.
    const { snoozed_until: _gone, ...woken } = store.question('b')!;
    store.apply(woken as QuestionView);
    expect(store.pending().map((x) => x.id)).toEqual(['b', 'a']);
  });

  it('card shows context, consequences and the recommendation, and answers with an option or free text', async () => {
    store.apply(q({ id: 'a', context: 'SYR-2Q0CH needs a phone run', why_now: 'Closing waits on it', refs: [{ kind: 'ticket', ref: 'SYR-2Q0CH', title: 'Questions and steering', status: 'in_progress', excerpt: 'Clear questions', resolved: true }] }));
    const fixture = TestBed.createComponent(QuestionCardComponent);
    fixture.componentRef.setInput('question', store.question('a')!);
    await settle(fixture);
    const root = fixture.nativeElement as HTMLElement;
    expect(byTestId(root, 'question-context')!.textContent).toContain('Closing waits on it');
    expect(byTestId(root, 'question-refs')!.textContent).toContain('Questions and steering');
    const yes = byTestId(root, 'question-option-option_1')!;
    expect(yes.textContent).toContain('Recommended');
    expect(yes.textContent).toContain('Closes today');
    expect(yes.textContent).toContain('Why: The e2e covers it');

    byTestId(root, 'question-other')!.click();
    await settle(fixture);
    const input = byTestId(root, 'question-other-input') as HTMLInputElement;
    input.value = 'Do the phone run Friday';
    input.dispatchEvent(new Event('input'));
    await settle(fixture);
    byTestId(root, 'question-other-send')!.click();
    await settle(fixture);
    expect(api['answerQuestion']).toHaveBeenCalledWith('a', { text: 'Do the phone run Friday' });
    fixture.componentRef.setInput('question', store.question('a')!);
    await settle(fixture);
    expect(byTestId(root, 'question-receipt')!.textContent).toContain('Sent “Do the phone run Friday”');
  });

  it('panel keyboard: j/k move, 1–9 answer, ? opens the side conversation, o delegates', async () => {
    store.apply(q({ id: 'a', impact: 'high' }));
    store.apply(q({ id: 'b', impact: 'medium' }));
    store.apply(q({ id: 'c', impact: 'low' }));
    store.open();
    const fixture = TestBed.createComponent(DecisionsDialogComponent);
    await settle(fixture);
    const key = (k: string) => document.dispatchEvent(new KeyboardEvent('keydown', { key: k, bubbles: true }));
    expect(store.selectedId()).toBe('a');
    key('j');
    expect(store.selectedId()).toBe('b');
    key('k');
    key('k');
    expect(store.selectedId()).toBe('a');
    key('?');
    await settle(fixture);
    expect(store.threadOpen()).toBe(true);
    expect(byTestId(fixture.nativeElement as HTMLElement, 'side-conversation')).not.toBeNull();
    key('Escape');
    expect(store.threadOpen()).toBe(false);
    key('2');
    await settle(fixture);
    expect(api['answerQuestion']).toHaveBeenCalledWith('a', { option_id: 'option_2' });
    key('j');
    expect(store.selectedId()).toBe('b');
    key('o');
    await settle(fixture);
    expect(api['delegateQuestion']).toHaveBeenCalledWith('b');
    // Keys typed into a field don't act on the queue.
    const input = document.createElement('input');
    document.body.appendChild(input);
    input.dispatchEvent(new KeyboardEvent('keydown', { key: '1', bubbles: true }));
    expect(api['answerQuestion']).toHaveBeenCalledTimes(1);
    input.remove();
  });

  it('side conversation asks, shows the draft, keeps the original options pinned and answerable', async () => {
    store.apply(q({ id: 'a' }));
    const fixture = TestBed.createComponent(SideConversationComponent);
    fixture.componentRef.setInput('question', store.question('a')!);
    await settle(fixture);
    const root = fixture.nativeElement as HTMLElement;
    const ta = byTestId(root, 'thread-input') as HTMLTextAreaElement;
    ta.value = 'What is SYR-2Q0CH and why do you recommend Yes?';
    ta.dispatchEvent(new Event('input'));
    await settle(fixture);
    byTestId(root, 'thread-send')!.click();
    await settle(fixture);
    expect(api['askAboutQuestion']).toHaveBeenCalledWith('a', 'What is SYR-2Q0CH and why do you recommend Yes?');

    store.apply({
      ...store.question('a')!,
      thread: { chat_id: 'fork', answerer: 'fork', status: 'idle', started_at: '', draft: { option_id: 'option_1', label: 'Yes' } },
      thread_account_label: 'Claude 2',
      machine_name: 'mac',
      messages: [
        { question_id: 'a', seq: 1, role: 'user', text: 'What is SYR-2Q0CH?', created_at: '' },
        { question_id: 'a', seq: 2, role: 'answerer', text: 'It is the questions epic.', created_at: '' },
      ],
    });
    fixture.componentRef.setInput('question', store.question('a')!);
    await settle(fixture);
    expect(byTestId(root, 'thread-answerer')!.textContent).toContain('Claude 2 on mac');
    expect(root.querySelectorAll('[data-testid="thread-answer"]').length).toBe(1);
    expect(byTestId(root, 'thread-draft')!.textContent).toContain('Yes');
    expect(byTestId(root, 'thread-option-option_2')).not.toBeNull();
    byTestId(root, 'thread-use-draft')!.click();
    await settle(fixture);
    expect(api['answerQuestion']).toHaveBeenCalledWith('a', { option_id: 'option_1', text: undefined });
  });

  it('prose question card offers one-click Dismiss while ask_user/elicitation cards never do (SYR-EN0RH)', async () => {
    // ask_user card must not show Dismiss.
    store.apply(q({ id: 'ask-1', source: 'ask_user' }));
    const askFix = TestBed.createComponent(QuestionCardComponent);
    askFix.componentRef.setInput('question', store.question('ask-1')!);
    await settle(askFix);
    expect(byTestId(askFix.nativeElement as HTMLElement, 'question-dismiss')).toBeNull();

    // elicitation card must not show Dismiss.
    store.apply(q({ id: 'el-1', source: 'elicitation', kind: 'permission' }));
    askFix.componentRef.setInput('question', store.question('el-1')!);
    await settle(askFix);
    expect(byTestId(askFix.nativeElement as HTMLElement, 'question-dismiss')).toBeNull();

    // abandoned ask_user card shows Dismiss and calls dismissQuestion.
    store.apply(q({ id: 'ask-abandoned', source: 'ask_user', abandoned: true }));
    askFix.componentRef.setInput('question', store.question('ask-abandoned')!);
    await settle(askFix);
    const abandonedDismissBtn = byTestId(askFix.nativeElement as HTMLElement, 'question-dismiss') as HTMLButtonElement;
    expect(abandonedDismissBtn).not.toBeNull();
    abandonedDismissBtn.click();
    await settle(askFix);
    expect(api['dismissQuestion']).toHaveBeenCalledWith('ask-abandoned');

    // prose card shows "Replied with a question", open free-text input, and "Not waiting on me".
    store.apply(
      q({
        id: 'prose-1',
        source: 'prose',
        prompt: 'Should I continue?',
        context: 'Should I continue? I think it is the correct thing to do.',
        options: [],
        allow_text: true,
      }),
    );
    const proseFix = TestBed.createComponent(QuestionCardComponent);
    proseFix.componentRef.setInput('question', store.question('prose-1')!);
    await settle(proseFix);
    const root = proseFix.nativeElement as HTMLElement;
    expect(root.textContent).toContain('Replied with a question');
    expect(byTestId(root, 'question-other-input')).not.toBeNull();
    const dismissBtn = byTestId(root, 'question-dismiss') as HTMLButtonElement;
    expect(dismissBtn).not.toBeNull();

    dismissBtn.click();
    await settle(proseFix);
    expect(api['dismissQuestion']).toHaveBeenCalledWith('prose-1');
    expect(store.acted()?.id).toBe('prose-1');
    expect(store.pending().some((x) => x.id === 'prose-1')).toBe(false);

    proseFix.componentRef.setInput('question', store.question('prose-1')!);
    await settle(proseFix);
    expect(byTestId(root, 'question-receipt')!.textContent).toContain('Dismissed: not waiting on you.');
  });

  it('keeps manual questions calm indefinitely and only escalates imminent auto-action deadlines', async () => {
    const decisions = TestBed.inject(DecisionsStore);
    store.now.set(NOW);
    decisions.now.set(NOW);

    // Newly arrived pending manual question -> arrived attention cue
    const fresh = q({ id: 'attn-1', blocked_since: new Date(NOW - 5_000).toISOString() });
    store.apply(fresh);

    expect(decisions.pillAttention()).toBe('arrived');

    const cardFix = TestBed.createComponent(QuestionCardComponent);
    cardFix.componentRef.setInput('question', store.question('attn-1')!);
    await settle(cardFix);
    const cardEl = byTestId(cardFix.nativeElement as HTMLElement, 'question-card')!;
    expect(cardEl.classList.contains('sy-dec-arrived')).toBe(true);
    expect(cardEl.getAttribute('data-attention')).toBe('arrived');

    const itemFix = TestBed.createComponent(DecisionItemComponent);
    itemFix.componentRef.setInput('entry', decisions.entries().find((e) => e.key === 'q:attn-1')!);
    await settle(itemFix);
    const itemBtn = (itemFix.nativeElement as HTMLElement).querySelector('button.sy-dec-item')!;
    expect(itemBtn.classList.contains('sy-dec-arrived')).toBe(true);
    expect(itemBtn.getAttribute('data-attention')).toBe('arrived');

    // Even after 10 minutes unanswered, a manual question stays calm (no escalation)
    const laterNow = NOW + 10 * 60_000;
    store.now.set(laterNow);
    decisions.now.set(laterNow);
    expect(questionEscalationReason(fresh, laterNow)).toBeNull();
    expect(decisions.hasEscalated()).toBe(false);
    expect(decisions.pillAttention()).not.toBe('escalated');

    await settle(cardFix);
    expect(cardEl.classList.contains('sy-dec-escalated')).toBe(false);

    itemFix.componentRef.setInput('entry', decisions.entries().find((e) => e.key === 'q:attn-1')!);
    await settle(itemFix);
    expect(itemBtn.classList.contains('sy-dec-escalated')).toBe(false);

    // An imminent auto-action deadline (within 15s) DOES escalate
    const imminent = q({
      id: 'attn-deadline',
      status: 'delegated',
      delegation: {
        state: 'decided',
        source: 'auto_permission',
        requested_at: new Date(laterNow - 80_000).toISOString(),
        requested_by: { actor: 'system', source: 'auto_permission' },
        decided_at: new Date(laterNow - 80_000).toISOString(),
        deliver_at: new Date(laterNow + DEADLINE_ESCALATION_MS - 5_000).toISOString(),
        label: 'Allow once',
      },
    });
    store.apply(imminent);
    expect(questionEscalationReason(imminent, laterNow)).toBe('deadline');
    expect(decisions.pillAttention()).toBe('escalated');
  });

  it('renders a live draining countdown bar and Hold/Resume toggle for deliver_at grace deadlines', async () => {
    const decisions = TestBed.inject(DecisionsStore);
    store.now.set(NOW);
    decisions.now.set(NOW);

    const delegated = q({
      id: 'grace-1',
      status: 'delegated',
      blocked_since: new Date(NOW - 10_000).toISOString(),
      delegation: {
        state: 'decided',
        requested_at: new Date(NOW - 30_000).toISOString(),
        requested_by: { actor: 'user' },
        decided_at: new Date(NOW - 30_000).toISOString(),
        deliver_at: new Date(NOW + 30_000).toISOString(),
        label: 'Yes',
        rationale: 'Matches prior preference',
      },
    });
    store.apply(delegated);
    store.now.set(NOW);
    decisions.now.set(NOW);

    const g0 = graceCountdown(delegated, NOW);
    expect(g0).not.toBeNull();
    expect(Math.round(g0!.percent)).toBe(50);

    const cardFix = TestBed.createComponent(QuestionCardComponent);
    cardFix.componentRef.setInput('question', store.question('grace-1')!);
    await settle(cardFix);

    const root = cardFix.nativeElement as HTMLElement;
    const bar = byTestId(root, 'question-grace-bar')!;
    const label = byTestId(root, 'question-grace-label')!;
    const holdBtn = byTestId(root, 'question-hold') as HTMLButtonElement;

    expect(bar.getAttribute('aria-valuenow')).toBe('50');
    expect(label.textContent).toContain('Auto-answering in 30s');
    expect(holdBtn.textContent?.trim()).toBe('Hold');

    // Also renders compact grace bar and label on DecisionItemComponent
    const itemFix = TestBed.createComponent(DecisionItemComponent);
    itemFix.componentRef.setInput('entry', decisions.entries().find((e) => e.key === 'q:grace-1')!);
    await settle(itemFix);
    expect(byTestId(itemFix.nativeElement as HTMLElement, 'decision-grace-bar')).not.toBeNull();
    expect(byTestId(itemFix.nativeElement as HTMLElement, 'decision-grace-label')!.textContent).toContain('Auto-answering in 30s');
    expect(byTestId(itemFix.nativeElement as HTMLElement, 'decision-ownership-badge')!.textContent?.trim()).toBe('Auto-deciding');

    // Advance 15s -> drains to 25% (15s left -> urgent/escalated)
    store.now.set(NOW + 15_000);
    await settle(cardFix);
    expect(bar.getAttribute('aria-valuenow')).toBe('25');
    expect(label.textContent).toContain('Auto-answering in 15s');
    expect(byTestId(root, 'question-card')!.classList.contains('sy-dec-escalated')).toBe(true);

    // Click Hold -> calls hub /hold, freezes progress at 25% even as clock advances, switches button to Resume
    holdBtn.click();
    await settle(cardFix);
    expect(api['holdQuestion']).toHaveBeenCalledWith('grace-1');
    cardFix.componentRef.setInput('question', store.question('grace-1')!);
    await settle(cardFix);
    expect(holdBtn.textContent?.trim()).toBe('Resume');
    expect(holdBtn.getAttribute('aria-pressed')).toBe('true');
    expect(label.textContent).toContain('Timer held · 15s left');

    // Rail item also reflects held state
    decisions.now.set(NOW + 15_000);
    itemFix.componentRef.setInput('entry', decisions.entries().find((e) => e.key === 'q:grace-1')!);
    await settle(itemFix);
    expect(byTestId(itemFix.nativeElement as HTMLElement, 'decision-grace-label')!.textContent).toContain('Timer held · 15s left');
    expect(byTestId(itemFix.nativeElement as HTMLElement, 'decision-grace-bar')!.classList.contains('sy-grace-bar-track-held')).toBe(true);

    store.now.set(NOW + 25_000);
    await settle(cardFix);
    expect(bar.getAttribute('aria-valuenow')).toBe('25');

    // Click Resume -> calls hub /resume, clears held_at, switches button back to Hold
    holdBtn.click();
    await settle(cardFix);
    expect(api['resumeQuestion']).toHaveBeenCalledWith('grace-1');
    store.now.set(NOW + 25_000);
    cardFix.componentRef.setInput('question', store.question('grace-1')!);
    await settle(cardFix);
    expect(holdBtn.textContent?.trim()).toBe('Hold');
    expect(holdBtn.getAttribute('aria-pressed')).toBe('false');
    expect(label.textContent).toContain('Auto-answering in 15s');
  });

  it('distinguishes Auto-approving permission countdowns from Auto-answering, and renders calm hard-stop badges without a bar', async () => {
    const decisions = TestBed.inject(DecisionsStore);
    store.now.set(NOW);
    decisions.now.set(NOW);

    // 1. Auto-permission 90s countdown -> "Auto-approving in 45s" on both card and rail item
    const autoPerm = q({
      id: 'perm-auto',
      kind: 'permission',
      source: 'elicitation',
      status: 'delegated',
      prompt: 'Run git status?',
      delegation: {
        state: 'decided',
        auto: true,
        source: 'auto_permission',
        requested_at: new Date(NOW - 45_000).toISOString(),
        requested_by: { actor: 'system', source: 'auto_permission' },
        decided_at: new Date(NOW - 45_000).toISOString(),
        deliver_at: new Date(NOW + 45_000).toISOString(),
        label: 'Allow once',
      },
    });
    store.apply(autoPerm);
    store.now.set(NOW);
    decisions.now.set(NOW);

    const gPerm = graceCountdown(autoPerm, NOW)!;
    expect(graceCountdownLabel(autoPerm, gPerm)).toBe('Auto-approving in 45s');

    const cardFix = TestBed.createComponent(QuestionCardComponent);
    cardFix.componentRef.setInput('question', store.question('perm-auto')!);
    await settle(cardFix);
    const cardRoot = cardFix.nativeElement as HTMLElement;
    expect(byTestId(cardRoot, 'question-grace-label')!.textContent).toContain('Auto-approving in 45s');
    expect(byTestId(cardRoot, 'question-grace-bar')!.getAttribute('aria-label')).toBe('Time remaining before auto-approval');
    expect(byTestId(cardRoot, 'question-hard-stop')).toBeNull();

    const itemFix = TestBed.createComponent(DecisionItemComponent);
    itemFix.componentRef.setInput('entry', decisions.entries().find((e) => e.key === 'q:perm-auto')!);
    await settle(itemFix);
    const itemRoot = itemFix.nativeElement as HTMLElement;
    expect(byTestId(itemRoot, 'decision-ownership-badge')!.textContent?.trim()).toBe('Auto-approving');
    expect(byTestId(itemRoot, 'decision-grace-label')!.textContent).toContain('Auto-approving in 45s');
    expect(byTestId(itemRoot, 'decision-grace-bar')).not.toBeNull();
    expect(byTestId(itemRoot, 'decision-hard-stop')).toBeNull();

    // 2. Hard-stop permission prompt -> no countdown bar, calm "Manual approval required" badge with reason
    const hardStop = q({
      id: 'perm-hardstop',
      kind: 'permission',
      source: 'elicitation',
      status: 'open',
      hard_stop: true,
      hard_stop_reason: 'privilege escalation (sudo)',
      prompt: 'Run sudo apt update?',
    });
    store.apply(hardStop);
    expect(graceCountdown(hardStop, NOW)).toBeNull();

    cardFix.componentRef.setInput('question', store.question('perm-hardstop')!);
    await settle(cardFix);
    expect(byTestId(cardRoot, 'question-grace-bar')).toBeNull();
    expect(byTestId(cardRoot, 'question-hard-stop')!.textContent).toContain('Manual approval required');
    expect(byTestId(cardRoot, 'question-hard-stop')!.textContent).toContain('privilege escalation (sudo)');

    itemFix.componentRef.setInput('entry', decisions.entries().find((e) => e.key === 'q:perm-hardstop')!);
    await settle(itemFix);
    expect(byTestId(itemRoot, 'decision-ownership-badge')!.textContent?.trim()).toBe('Waiting on you');
    expect(byTestId(itemRoot, 'decision-grace-bar')).toBeNull();
    expect(byTestId(itemRoot, 'decision-hard-stop')!.textContent).toContain('Manual approval required');
    expect(byTestId(itemRoot, 'decision-hard-stop')!.textContent).toContain('privilege escalation (sudo)');

    // 3. Permission prompt with timer Off (open, no delegation, not hard_stop) -> neither countdown bar nor hard-stop badge
    const offPerm = q({
      id: 'perm-off',
      kind: 'permission',
      source: 'elicitation',
      status: 'open',
      prompt: 'Run npm test?',
    });
    store.apply(offPerm);
    expect(graceCountdown(offPerm, NOW)).toBeNull();

    cardFix.componentRef.setInput('question', store.question('perm-off')!);
    await settle(cardFix);
    expect(byTestId(cardRoot, 'question-grace-bar')).toBeNull();
    expect(byTestId(cardRoot, 'question-hard-stop')).toBeNull();

    itemFix.componentRef.setInput('entry', decisions.entries().find((e) => e.key === 'q:perm-off')!);
    await settle(itemFix);
    expect(byTestId(itemRoot, 'decision-ownership-badge')!.textContent?.trim()).toBe('Waiting on you');
    expect(byTestId(itemRoot, 'decision-grace-bar')).toBeNull();
    expect(byTestId(itemRoot, 'decision-hard-stop')).toBeNull();
  });

  it('segments Decisions rail into Auto-deciding, Waiting on you, and Decided receipts with ownership badges', async () => {
    const decisions = TestBed.inject(DecisionsStore);
    store.now.set(NOW);
    decisions.now.set(NOW);

    // Waiting on you (manual)
    store.apply(q({ id: 'seg-manual', prompt: 'Pick a database?' }));
    // Auto-deciding (countdown)
    store.apply(
      q({
        id: 'seg-auto',
        status: 'delegated',
        prompt: 'Use recommended migration?',
        delegation: {
          state: 'decided',
          auto: true,
          source: 'recommendation',
          requested_at: new Date(NOW - 10_000).toISOString(),
          requested_by: { actor: 'system' },
          decided_at: new Date(NOW - 10_000).toISOString(),
          deliver_at: new Date(NOW + 50_000).toISOString(),
          label: 'Yes',
        },
      }),
    );
    // Decided (recent receipt)
    store.apply(
      q({
        id: 'seg-decided',
        status: 'answered',
        prompt: 'Allow git status?',
        answer: { label: 'Allow once', by: { actor: 'system', source: 'auto_permission' }, at: new Date(NOW - 2_000).toISOString() },
      }),
    );

    const railFix = TestBed.createComponent(DecisionsRailComponent);
    await settle(railFix);
    const root = railFix.nativeElement as HTMLElement;

    expect(byTestId(root, 'rail-heading')?.textContent?.trim()).toBe('Decisions · 2');
    const autoSeg = byTestId(root, 'decisions-segment-auto')!;
    const waitingSeg = byTestId(root, 'decisions-segment-waiting')!;
    const decidedSeg = byTestId(root, 'decisions-segment-decided')!;

    expect(autoSeg.textContent).toContain('Auto-deciding · 1');
    expect(autoSeg.querySelector('[data-testid="decision-ownership-badge"]')?.textContent?.trim()).toBe('Auto-deciding');

    expect(waitingSeg.textContent).toContain('Waiting on you · 1');
    expect(waitingSeg.querySelector('[data-testid="decision-ownership-badge"]')?.textContent?.trim()).toBe('Waiting on you');

    expect(decidedSeg.textContent).toContain('Decided · 1');
    expect(decidedSeg.querySelector('[data-testid="decision-ownership-badge"]')?.textContent?.trim()).toBe('Decided');
  });

  it('uses a 10m (600_000ms) default grace window fallback and formats multi-minute countdown labels', () => {
    expect(DEFAULT_GRACE_WINDOW_MS).toBe(600_000);

    // When decided_at is omitted, graceCountdown falls back to the 10m (600s) default window.
    const fallbackQ = q({
      id: 'grace-10m-fallback',
      status: 'delegated',
      delegation: {
        state: 'decided',
        requested_at: '',
        requested_by: { actor: 'system', source: 'autopilot' },
        auto: true,
        source: 'recommendation',
        autonomy_level: 'auto_override',
        deliver_at: new Date(NOW + 300_000).toISOString(),
        label: 'Yes',
      },
    });
    const g = graceCountdown(fallbackQ, NOW)!;
    expect(g).not.toBeNull();
    expect(g.totalMs).toBe(600_000);
    expect(Math.round(g.percent)).toBe(50);
    expect(g.urgent).toBe(false);
    expect(graceCountdownLabel(fallbackQ, g)).toBe('Auto-answering in 5m');

    // Held 9m label formatting.
    expect(graceCountdownLabel(fallbackQ, { held: true, remainingSeconds: 540 })).toBe('Timer held · 9m left');
  });

  it('groups open cards across sessions by shared group_key or referenced ticket SIDs, keeping single cards ungrouped', () => {
    const decisions = TestBed.inject(DecisionsStore);
    store.now.set(NOW);
    decisions.now.set(NOW);

    // Syre issue IDs in any case, bare or as the ID of an ID-slug reference; ka IDs as written.
    // A word shaped like an issue ID ("inspect") counts only when it names a known ticket.
    const known = (sid: string) => sid === 'i8bygs' || sid === 'ih4xv9';
    expect(extractTicketSids(['Inspect i8bygs and IH4XV9-epic-cleanup and SYR-2Q0CH; inspect it'], known)).toEqual(['i8bygs', 'ih4xv9', 'SYR-2Q0CH']);
    expect(extractTicketSids(['Should I inspect the increase?'], known)).toEqual([]);
    expect(normalizeTicketRef(' IH4XV9-epic-cleanup ')).toBe('ih4xv9');
    expect(normalizeTicketRef('SYR-2Q0CH')).toBe('SYR-2Q0CH');
    seedTickets('i8bygs', 'ih4xv9');

    // Two cards from different sessions sharing group_key
    store.apply(q({ id: 'g1', chat_id: 'c1', blocks: ['i1', 'i2'], group_key: 'ticket:i8bygs', group_label: 'I8BYGS-grouping Grouping' }));
    store.apply(q({ id: 'g2', chat_id: 'c2', impact: 'low', group_key: 'ticket:I8BYGS-grouping' }));
    // Single card with its own ticket stays ungrouped
    store.apply(q({ id: 'solo', chat_id: 'c3', blocks: ['i3'], group_key: 'ticket:is0101' }));
    // Two cards from different sessions with chat: group_keys that both mention ih4xv9 in text/refs
    store.apply(q({ id: 't1', chat_id: 'c4', impact: 'high', group_key: 'chat:c4', prompt: 'Should I move IH4XV9-epic-cleanup?' }));
    store.apply(
      q({
        id: 't2',
        chat_id: 'c5',
        impact: 'low',
        group_key: 'chat:c5',
        prompt: 'Ready to close?',
        refs: [{ kind: 'ticket', ref: 'ih4xv9', title: 'Epic cleanup', resolved: true }],
      }),
    );

    const grouped = decisions.groupedEntries();
    expect(grouped.map((it) => it.kind)).toEqual(['group', 'single', 'group']);

    const firstGroup = grouped[0];
    expect(firstGroup.kind).toBe('group');
    if (firstGroup.kind === 'group') {
      expect(firstGroup.label).toBe('I8BYGS-grouping Grouping');
      expect(firstGroup.sessionCount).toBe(2);
      expect(firstGroup.entries.map((e) => e.question?.id)).toEqual(['g1', 'g2']);
    }

    const soloItem = grouped[1];
    expect(soloItem.kind).toBe('single');
    if (soloItem.kind === 'single') {
      expect(soloItem.entry.question?.id).toBe('solo');
    }

    const ticketGroup = grouped[2];
    expect(ticketGroup.kind).toBe('group');
    if (ticketGroup.kind === 'group') {
      expect(ticketGroup.label).toBe('IH4XV9 Epic cleanup');
      expect(ticketGroup.sessionCount).toBe(2);
      expect(ticketGroup.entries.map((e) => e.question?.id)).toEqual(['t1', 't2']);
    }

    // Two unrelated cards in the same session with chat:c9 remain ungrouped
    const sameChat = groupDecisionEntries([
      { key: 'q:x1', kind: 'question', ownership: 'waiting_on_you', tag: 'P2', title: 'One?', meta: '', at: '', sid: 'qx1', pending: true, question: q({ id: 'x1', chat_id: 'c9', group_key: 'chat:c9', prompt: 'One?' }) },
      { key: 'q:x2', kind: 'question', ownership: 'waiting_on_you', tag: 'P2', title: 'Two?', meta: '', at: '', sid: 'qx2', pending: true, question: q({ id: 'x2', chat_id: 'c9', group_key: 'chat:c9', prompt: 'Two?' }) },
    ], () => true);
    expect(sameChat.every((it) => it.kind === 'single')).toBe(true);
  });

  it('renders cross-session groups in DecisionsRail with count and working Answer all / Dismiss all actions', async () => {
    const decisions = TestBed.inject(DecisionsStore);
    store.now.set(NOW);
    decisions.now.set(NOW);

    // 1. Single card renders ungrouped (no group header/container)
    store.apply(q({ id: 'only', chat_id: 'c1', group_key: 'ticket:i4ne11', prompt: 'Only question?' }));
    const railFix = TestBed.createComponent(DecisionsRailComponent);
    await settle(railFix);
    const railRoot = railFix.nativeElement as HTMLElement;
    expect(railRoot.querySelectorAll('[data-testid="decision-group"]').length).toBe(0);
    expect(railRoot.querySelectorAll('sy-decision-item').length).toBe(1);

    // 2. Two dismissible prose cards across sessions referencing i8bygs -> grouped with Dismiss all & Answer all
    seedTickets('i8bygs');
    store.apply(q({ id: 'p1', chat_id: 'c2', source: 'prose', prompt: 'Proceed with I8BYGS?', options: [], allow_text: true }));
    store.apply(q({ id: 'p2', chat_id: 'c3', source: 'prose', prompt: 'Also update docs for i8bygs-grouping?', options: [], allow_text: true }));
    await settle(railFix);

    const groups = railRoot.querySelectorAll('[data-testid="decision-group"]');
    expect(groups.length).toBe(1);
    const grpEl = groups[0] as HTMLElement;
    expect(byTestId(grpEl, 'decision-group-count')?.textContent?.trim()).toBe('2');
    expect(byTestId(grpEl, 'decision-group-answer-all')).not.toBeNull();
    expect(byTestId(grpEl, 'decision-group-dismiss-all')).not.toBeNull();

    // Click Dismiss all -> dismisses both prose questions
    byTestId(grpEl, 'decision-group-dismiss-all')!.click();
    await settle(railFix);
    expect(api['dismissQuestion']).toHaveBeenCalledWith('p1');
    expect(api['dismissQuestion']).toHaveBeenCalledWith('p2');
    expect(railRoot.querySelectorAll('[data-testid="decision-group"]').length).toBe(0);

    // 3. Two non-dismissible ask_user cards across sessions sharing group_key -> hides Dismiss all, Answer all answers both
    store.apply(q({ id: 'a1', chat_id: 'c4', source: 'ask_user', group_key: 'ticket:ibx1k1', prompt: 'Ship v1?' }));
    store.apply(q({ id: 'a2', chat_id: 'c5', source: 'ask_user', group_key: 'ticket:ibx1k1', prompt: 'Tag v1?' }));
    await settle(railFix);

    const groupItem = decisions.groupedEntries().find((it) => it.kind === 'group');
    expect(groupItem?.kind).toBe('group');
    const grpFix = TestBed.createComponent(DecisionGroupComponent);
    grpFix.componentRef.setInput('group', groupItem!);
    await settle(grpFix);
    const grpRoot = grpFix.nativeElement as HTMLElement;
    expect(byTestId(grpRoot, 'decision-group-dismiss-all')).toBeNull();

    byTestId(grpRoot, 'decision-group-answer-all')!.click();
    await settle(grpFix);
    const input = byTestId(grpRoot, 'decision-group-answer-input') as HTMLInputElement;
    input.value = 'Go ahead with both';
    input.dispatchEvent(new Event('input'));
    await settle(grpFix);
    byTestId(grpRoot, 'decision-group-answer-send')!.click();
    await settle(grpFix);

    expect(api['answerQuestion']).toHaveBeenCalledWith('a1', { text: 'Go ahead with both' });
    expect(api['answerQuestion']).toHaveBeenCalledWith('a2', { text: 'Go ahead with both' });
  });

  it('surfaces High impact, Hard to reverse, and Blocks N pills only when applicable on DecisionItem and QuestionCard', async () => {
    const decisions = TestBed.inject(DecisionsStore);
    store.now.set(NOW);
    decisions.now.set(NOW);

    // High impact + hard_to_reverse + 2 blocks -> shows all 3 pills
    store.apply(
      q({
        id: 'hi',
        impact: 'high',
        reversibility: 'hard_to_reverse',
        blocks: ['i1', 'i2'],
      }),
    );
    // Medium/reversible with no blocks -> shows zero metadata pills (clutter-free)
    store.apply(
      q({
        id: 'calm',
        impact: 'medium',
        reversibility: 'reversible',
        blocks: [],
      }),
    );

    const hiEntry = decisions.entries().find((e) => e.key === 'q:hi')!;
    const calmEntry = decisions.entries().find((e) => e.key === 'q:calm')!;

    const itemFix = TestBed.createComponent(DecisionItemComponent);
    itemFix.componentRef.setInput('entry', hiEntry);
    await settle(itemFix);
    let root = itemFix.nativeElement as HTMLElement;
    expect(byTestId(root, 'decision-impact-badge')?.textContent?.trim()).toBe('High impact');
    expect(byTestId(root, 'decision-reversibility-badge')?.textContent?.trim()).toBe('Hard to reverse');
    expect(byTestId(root, 'decision-blocks-badge')?.textContent?.trim()).toBe('Blocks 2');

    itemFix.componentRef.setInput('entry', calmEntry);
    await settle(itemFix);
    root = itemFix.nativeElement as HTMLElement;
    expect(byTestId(root, 'decision-impact-badge')).toBeNull();
    expect(byTestId(root, 'decision-reversibility-badge')).toBeNull();
    expect(byTestId(root, 'decision-blocks-badge')).toBeNull();

    const cardFix = TestBed.createComponent(QuestionCardComponent);
    cardFix.componentRef.setInput('question', store.question('hi')!);
    await settle(cardFix);
    root = cardFix.nativeElement as HTMLElement;
    expect(byTestId(root, 'question-impact-badge')?.textContent?.trim()).toBe('High impact');
    expect(byTestId(root, 'question-reversibility-badge')?.textContent?.trim()).toBe('Hard to reverse');
    expect(byTestId(root, 'question-blocks-badge')?.textContent?.trim()).toBe('Blocks 2');

    cardFix.componentRef.setInput('question', store.question('calm')!);
    await settle(cardFix);
    root = cardFix.nativeElement as HTMLElement;
    expect(byTestId(root, 'question-metadata-pills')).toBeNull();
    expect(byTestId(root, 'question-impact-badge')).toBeNull();
    expect(byTestId(root, 'question-reversibility-badge')).toBeNull();
    expect(byTestId(root, 'question-blocks-badge')).toBeNull();
  });

  it('renders Orchestrator Proposal Review card with countdown, Hold/Resume, Accept now, and compact DecisionItem preview (SYR-PQSER)', async () => {
    const decisions = TestBed.inject(DecisionsStore);
    store.now.set(NOW);
    decisions.now.set(NOW);

    const proposal = q({
      id: 'prop-1',
      status: 'delegated',
      prompt: 'Which queue backend should we use?',
      context: 'We need durable retries across worker restarts.',
      options: [
        { id: 'option_1', label: 'In-memory', consequence: 'Fast but ephemeral' },
        { id: 'option_2', label: 'SQLite WAL', consequence: 'Durable and zero external deps' },
      ],
      delegation: {
        state: 'decided',
        source: 'orchestrator',
        autonomy_level: 'auto_override',
        requested_at: new Date(NOW - 120_000).toISOString(),
        requested_by: { actor: 'system', source: 'autopilot' },
        decided_at: new Date(NOW - 120_000).toISOString(),
        deliver_at: new Date(NOW + 480_000).toISOString(),
        option_id: 'option_2',
        label: 'SQLite WAL',
        rationale: 'Matches the existing single-binary hub architecture and survives restarts.',
      },
    });
    store.apply(proposal);
    store.now.set(NOW);
    decisions.now.set(NOW);

    const cardFix = TestBed.createComponent(QuestionCardComponent);
    cardFix.componentRef.setInput('question', store.question('prop-1')!);
    await settle(cardFix);
    const root = cardFix.nativeElement as HTMLElement;

    // 1. Proposal card clearly separates original question/context from Orchestrator's proposed answer & rationale
    expect(byTestId(root, 'question-title')!.textContent).toContain('Which queue backend should we use?');
    expect(byTestId(root, 'question-context')!.textContent).toContain('durable retries');
    expect(byTestId(root, 'question-proposal-card')).not.toBeNull();
    expect(byTestId(root, 'question-proposal-heading')!.textContent).toContain("Orchestrator's Proposed Answer");
    expect(byTestId(root, 'question-proposal-choice')!.textContent).toContain('SQLite WAL');
    expect(byTestId(root, 'question-proposal-rationale')!.textContent).toContain('single-binary hub architecture');
    expect(byTestId(root, 'question-grace-label')!.textContent).toContain('Auto-answering in 8m');
    expect(byTestId(root, 'question-grace-bar')!.getAttribute('aria-valuenow')).toBe('80');
    // Options are collapsed behind Veto / Choose differently by default
    expect(byTestId(root, 'question-veto-picker')).toBeNull();
    expect(byTestId(root, 'question-option-option_1')).toBeNull();

    // Compact preview in DecisionItemComponent
    const itemFix = TestBed.createComponent(DecisionItemComponent);
    itemFix.componentRef.setInput('entry', decisions.entries().find((e) => e.key === 'q:prop-1')!);
    await settle(itemFix);
    const itemRoot = itemFix.nativeElement as HTMLElement;
    expect(byTestId(itemRoot, 'decision-proposal-preview')!.textContent).toContain('Orchestrator proposes:');
    expect(byTestId(itemRoot, 'decision-proposal-preview')!.textContent).toContain('SQLite WAL');

    // 2. Hub-held state: Hold pauses countdown and shows Held pill; Resume restarts it
    const holdBtn = byTestId(root, 'question-hold') as HTMLButtonElement;
    holdBtn.click();
    await settle(cardFix);
    expect(api['holdQuestion']).toHaveBeenCalledWith('prop-1');
    cardFix.componentRef.setInput('question', store.question('prop-1')!);
    await settle(cardFix);
    expect(byTestId(root, 'question-proposal-held-pill')!.textContent?.trim()).toBe('Held');
    expect(byTestId(root, 'question-grace-label')!.textContent).toContain('Timer held · 8m left');
    expect(holdBtn.textContent?.trim()).toBe('Resume');

    // 3. Accept now works even while held -> commits immediately via /accept
    const acceptBtn = byTestId(root, 'question-accept-now') as HTMLButtonElement;
    acceptBtn.click();
    await settle(cardFix);
    expect(api['acceptQuestion']).toHaveBeenCalledWith('prop-1');
    expect(store.acted()?.id).toBe('prop-1');
    cardFix.componentRef.setInput('question', store.question('prop-1')!);
    await settle(cardFix);
    expect(byTestId(root, 'question-proposal-card')).toBeNull();
    expect(byTestId(root, 'question-receipt')!.textContent).toContain('Sent “SQLite WAL”');
  });

  it('expands option picker & custom input on Veto / Choose differently, highlighting the proposed option (SYR-PQSER)', async () => {
    store.now.set(NOW);
    const proposal = q({
      id: 'prop-veto',
      status: 'delegated',
      prompt: 'Choose serializer format?',
      allow_text: true,
      options: [
        { id: 'option_1', label: 'JSON', consequence: 'Human readable' },
        { id: 'option_2', label: 'CBOR', consequence: 'Compact binary' },
      ],
      delegation: {
        state: 'decided',
        source: 'orchestrator',
        requested_at: new Date(NOW - 60_000).toISOString(),
        requested_by: { actor: 'system' },
        decided_at: new Date(NOW - 60_000).toISOString(),
        deliver_at: new Date(NOW + 540_000).toISOString(),
        option_id: 'option_2',
        label: 'CBOR',
        rationale: 'Lower wire overhead for telemetry.',
      },
    });
    store.apply(proposal);

    const cardFix = TestBed.createComponent(QuestionCardComponent);
    cardFix.componentRef.setInput('question', store.question('prop-veto')!);
    await settle(cardFix);
    const root = cardFix.nativeElement as HTMLElement;

    // Click Veto / Choose differently -> expands options + custom input
    const vetoBtn = byTestId(root, 'question-veto-toggle') as HTMLButtonElement;
    expect(vetoBtn.getAttribute('aria-expanded')).toBe('false');
    vetoBtn.click();
    await settle(cardFix);
    expect(vetoBtn.getAttribute('aria-expanded')).toBe('true');
    expect(byTestId(root, 'question-veto-picker')).not.toBeNull();
    expect(byTestId(root, 'question-other-input')).not.toBeNull();

    // Proposed option is visually marked with data-proposed and badge; alternative is not
    const opt1 = byTestId(root, 'question-option-option_1') as HTMLButtonElement;
    const opt2 = byTestId(root, 'question-option-option_2') as HTMLButtonElement;
    expect(opt1.getAttribute('data-proposed')).toBeNull();
    expect(opt2.getAttribute('data-proposed')).toBe('true');
    expect(opt2.querySelector('[data-testid="question-option-proposed-badge"]')?.textContent?.trim()).toBe("Orchestrator's choice");

    // Picking the alternative option vetoes/answers via answerQuestion
    opt1.click();
    await settle(cardFix);
    expect(api['answerQuestion']).toHaveBeenCalledWith('prop-veto', { option_id: 'option_1' });

    // Also works cleanly for recommendation proposals with custom text veto
    const recProposal = q({
      id: 'prop-rec',
      status: 'delegated',
      prompt: 'Run integration tests?',
      allow_text: true,
      delegation: {
        state: 'decided',
        source: 'recommendation',
        requested_at: new Date(NOW - 30_000).toISOString(),
        requested_by: { actor: 'system' },
        decided_at: new Date(NOW - 30_000).toISOString(),
        deliver_at: new Date(NOW + 570_000).toISOString(),
        option_id: 'option_1',
        label: 'Yes',
        rationale: 'Agent recommended running full suite.',
      },
    });
    store.apply(recProposal);
    cardFix.componentRef.setInput('question', store.question('prop-rec')!);
    await settle(cardFix);
    expect(byTestId(root, 'question-proposal-heading')!.textContent).toContain("Autopilot's Proposed Answer");
    // Veto state resets for the new question
    expect(byTestId(root, 'question-veto-picker')).toBeNull();

    byTestId(root, 'question-veto-toggle')!.click();
    await settle(cardFix);
    const input = byTestId(root, 'question-other-input') as HTMLInputElement;
    input.value = 'Run smoke tests only';
    input.dispatchEvent(new Event('input'));
    await settle(cardFix);
    byTestId(root, 'question-other-send')!.click();
    await settle(cardFix);
    expect(api['answerQuestion']).toHaveBeenCalledWith('prop-rec', { text: 'Run smoke tests only' });
  });

  it('renders calm Orchestrator-escalated banner on card and DecisionItem (SYR-PQSER)', async () => {
    const decisions = TestBed.inject(DecisionsStore);
    store.now.set(NOW);
    decisions.now.set(NOW);

    const escalatedQ = q({
      id: 'esc-1',
      status: 'open',
      prompt: 'Drop deprecated v1 webhook endpoints?',
      delegation: {
        state: 'escalated',
        source: 'orchestrator',
        requested_at: new Date(NOW - 40_000).toISOString(),
        requested_by: { actor: 'system' },
        escalation_reason: 'Requires product owner sign-off on breaking external clients.',
      },
    });
    store.apply(escalatedQ);
    store.now.set(NOW);
    decisions.now.set(NOW);

    const cardFix = TestBed.createComponent(QuestionCardComponent);
    cardFix.componentRef.setInput('question', store.question('esc-1')!);
    await settle(cardFix);
    const root = cardFix.nativeElement as HTMLElement;

    const banner = byTestId(root, 'question-escalated-banner')!;
    expect(banner).not.toBeNull();
    expect(banner.textContent).toContain('Orchestrator escalated to you');
    expect(banner.textContent).toContain('Requires product owner sign-off on breaking external clients.');
    expect(byTestId(root, 'question-proposal-card')).toBeNull();
    expect(byTestId(root, 'question-grace-bar')).toBeNull();
    // Options are immediately visible for the human to answer
    expect(byTestId(root, 'question-option-option_1')).not.toBeNull();

    const itemFix = TestBed.createComponent(DecisionItemComponent);
    itemFix.componentRef.setInput('entry', decisions.entries().find((e) => e.key === 'q:esc-1')!);
    await settle(itemFix);
    const itemRoot = itemFix.nativeElement as HTMLElement;
    expect(byTestId(itemRoot, 'decision-ownership-badge')!.textContent?.trim()).toBe('Waiting on you');
    expect(byTestId(itemRoot, 'decision-escalated-reason')!.textContent).toContain('Escalated:');
    expect(byTestId(itemRoot, 'decision-escalated-reason')!.textContent).toContain('Requires product owner sign-off');
  });

  it('renders a compact permission card without raw JSON by default and answers cleanly', async () => {
    store.apply(
      q({
        id: 'perm-1',
        kind: 'permission',
        source: 'elicitation',
        prompt: 'git -C /Users/bsant/src/oss/syre push',
        context: '',
        why_now: '',
        permission: {
          action: 'run',
          summary: 'Push main branch to origin',
          command: 'git -C /Users/bsant/src/oss/syre push',
          note: 'Outside sandbox',
          raw: '{"BypassSandbox":true,"CommandLine":"git -C /Users/bsant/src/oss/syre push"}',
        },
        options: [
          { id: 'allow_once', label: 'Allow', kind: 'allow_once' },
          { id: 'reject_once', label: 'Deny', kind: 'reject_once' },
        ],
      }),
    );
    const fix = TestBed.createComponent(PermissionCardComponent);
    fix.componentRef.setInput('question', store.question('perm-1')!);
    fix.componentRef.setInput('compact', true);
    await settle(fix);
    const root = fix.nativeElement as HTMLElement;

    expect(byTestId(root, 'permission-action')!.textContent).toContain('Allow command');
    expect(byTestId(root, 'permission-summary')!.textContent).toContain('Push main branch to origin');
    expect(byTestId(root, 'permission-note')!.textContent).toContain('Outside sandbox');
    expect(byTestId(root, 'permission-command')!.textContent).toContain('git -C /Users/bsant/src/oss/syre push');
    expect(byTestId(root, 'permission-raw')).toBeNull();
    expect(root.textContent).not.toContain('BypassSandbox');
    expect(root.textContent).not.toContain('Why now');

    byTestId(root, 'question-option-allow_once')!.click();
    await settle(fix);
    expect(api['answerQuestion']).toHaveBeenCalledWith('perm-1', { option_id: 'allow_once', text: undefined });
  });
});
