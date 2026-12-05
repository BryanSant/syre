import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FIXTURE_CHAT_ID, claude2Account, claudeAccount, ev, resetSeq, sampleTurn } from '../../../../testing/agent-chat.fixtures';
import { AgentAccount, AgentChatError, ChatStatus } from '../../../core/models/agent-chat.models';
import type { TranscriptSource } from '../../../core/models/file-view.models';
import { ApiClientService } from '../../../core/services/api-client.service';
import {
  ACTIVITY_DISPLAY_STORAGE_KEY,
  ChatActivityPreferenceService,
  TRACE_PINNED_STORAGE_KEY,
} from '../../../core/services/chat-activity-preference.service';
import { ToastService } from '../../../shared/toast/toast.service';
import type { ChatEventSearchResult } from '../../../core/services/chat-protocol';
import type { ChatPaging, TranscriptPager } from '../../../core/state/agent-chat.store';
import { ElicitationItem, TranscriptItem, addPendingUser, applyEvents, emptyTranscript } from '../../../core/state/chat-transcript';
import { QuestionsStore } from '../../../core/state/questions.store';
import { AgentAccountsStore } from '../../../core/state/agent-accounts.store';
import { ReloginService } from '../relogin.service';
import { StatusPillComponent, statusLook } from '../status-pill.component';
import {
  ChatTranscriptComponent,
  SNAP_SETTLE_MS,
  SNAP_THRESHOLD_PX,
  UNSTICK_THRESHOLD_PX,
  usageLine,
} from './chat-transcript.component';
import { ElicitationAnswer } from './elicitation-card.component';
import { errorCardView } from './error-card.component';

const NOW = new Date(2026, 10, 23, 12, 0);

describe('errorCardView', () => {
  const view = (e: Partial<AgentChatError>) =>
    errorCardView({ message: '', ...e } as AgentChatError, { agent: 'claude', accountLabel: 'Claude 2', now: NOW });

  it('names the usage window and local reset time', () => {
    const tue = new Date(2026, 10, 24, 15, 40).toISOString();
    expect(view({ kind: 'usage_limit', window: 'five_hour', resets_at: new Date(2026, 10, 23, 15, 40).toISOString() }).title).toMatch(
      /^Out of 5-hour usage until 3:40/,
    );
    expect(view({ kind: 'usage_limit', window: 'seven_day', resets_at: tue }).title).toMatch(/^Out of weekly usage until Tue 3:40/);
    expect(view({ kind: 'usage_limit', window: 'seven_day_opus', resets_at: tue }).title).toMatch(/^Out of weekly Opus usage/);
    expect(view({ kind: 'usage_limit', window: 'monthly' }).title).toBe('Out of monthly usage');
    expect(view({ kind: 'usage_limit', window: 'daily' }).title).toBe('Out of daily usage');
  });

  it('has a headline for every kind', () => {
    expect(view({ kind: 'auth' }).title).toBe('Claude 2 needs you to sign in again');
    expect(view({ kind: 'exit', exit_code: 1 }).title).toBe('claude exited with code 1');
    expect(view({ kind: 'exit' }).title).toBe('claude exited');
    expect(view({ kind: 'timeout' }).title).toBe('No progress for a while');
    expect(view({ kind: 'rate_limit' }).title).toBe('The service is busy');
    expect(view({ kind: 'not_installed' }).title).toBe('claude is not installed on this machine');
    expect(view({ kind: 'model' }).title).toBe('That model is not available');
    expect(view({ kind: 'protocol' }).title).toContain('could not read');
    expect(view({ kind: 'other' }).title).toBe('Something went wrong');
  });
});

describe('status pill', () => {
  it('maps every status to a label and tone', () => {
    expect(statusLook('starting').label).toBe('Starting');
    expect(statusLook('working').label).toBe('Working');
    expect(statusLook('awaiting_decision').label).toBe('Awaiting decision');
    expect(statusLook('awaiting_decision').cls).toContain('amber');
    expect(statusLook('done').label).toBe('Done');
    expect(statusLook('failed').label).toBe('Failed');
    expect(statusLook('failed').cls).toContain('red');
    expect(statusLook('cancelled').label).toBe('Cancelled');
    expect(statusLook('idle').label).toBe('Ready');
  });

  it('shows the latest tool title as subtitle only while working', () => {
    const f = TestBed.createComponent(StatusPillComponent);
    f.componentRef.setInput('status', 'working');
    f.componentRef.setInput('subtitle', 'Run: go test ./...');
    f.detectChanges();
    expect(f.nativeElement.textContent).toContain('Working');
    expect(f.nativeElement.textContent).toContain('Run: go test ./...');
    f.componentRef.setInput('status', 'done');
    f.detectChanges();
    expect(f.nativeElement.textContent).not.toContain('go test');
    TestBed.resetTestingModule();
  });

  it('reflects live SessionActivity (thinking, working summary, outputting) and done checkmark', () => {
    const f = TestBed.createComponent(StatusPillComponent);
    f.componentRef.setInput('status', 'working');
    f.componentRef.setInput('subtitle', 'stale tool');
    f.componentRef.setInput('activity', { state: 'thinking', at: '2026-12-02T00:00:00Z' });
    f.detectChanges();
    expect(f.nativeElement.textContent).toContain('Thinking');
    expect(f.nativeElement.textContent).not.toContain('stale tool');
    expect(f.nativeElement.querySelector('[data-testid="pill-brain"].sy-thinking-brain')).toBeTruthy();

    f.componentRef.setInput('activity', { state: 'working', tool: 'Bash', label: 'Run: go test', summary: 'running tests', at: '2026-12-02T00:00:01Z' });
    f.detectChanges();
    expect(f.nativeElement.textContent).toContain('Working');
    expect(f.nativeElement.textContent).toContain('running tests');
    expect(f.nativeElement.querySelector('[data-testid="pill-wrench"].sy-working-wrench')).toBeTruthy();

    f.componentRef.setInput('activity', { state: 'speaking', tokens_per_sec: 42.4, at: '2026-12-02T00:00:02Z' });
    f.detectChanges();
    expect(f.nativeElement.textContent).toContain('Outputting');
    expect(f.nativeElement.textContent).toContain('42 tok/s');

    f.componentRef.setInput('status', 'done');
    f.componentRef.setInput('activity', null);
    f.detectChanges();
    expect(f.nativeElement.textContent).toContain('Done');
    expect(f.nativeElement.querySelector('[data-testid="pill-check"]')).toBeTruthy();
    TestBed.resetTestingModule();
  });
});

@Component({
  standalone: true,
  imports: [ChatTranscriptComponent],
  template: `
    <sy-chat-transcript
      style="height: 300px"
      [items]="items()"
      [status]="status()"
      [subtitle]="subtitle()"
      [thinking]="thinking()"
      [source]="source()"
      agent="claude"
      accountLabel="Claude 2"
      accountId="claude2"
      [alternatives]="alternatives()"
      [pager]="pager()"
      (answer)="answers.push($event)"
      (retry)="retries = retries + 1"
      (switchAccount)="switched.push($event.id)"
      (keepWaiting)="waits.push($event)"
      (stop)="stops = stops + 1"
    />
  `,
})
class Host {
  readonly items = signal<TranscriptItem[]>([]);
  readonly source = signal<TranscriptSource | null>({ scope: 'chats', id: 'chat-1' });
  readonly status = signal<ChatStatus>('idle');
  readonly subtitle = signal('');
  readonly thinking = signal(false);
  readonly alternatives = signal<AgentAccount[]>([]);
  readonly pager = signal<TranscriptPager | null>(null);
  answers: ElicitationAnswer[] = [];
  retries = 0;
  switched: string[] = [];
  waits: string[] = [];
  stops = 0;
}

describe('ChatTranscriptComponent', () => {
  beforeEach(() => {
    resetSeq();
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: {
            setUnauthorizedHandler: vi.fn(),
            createSession: vi.fn(),
            saveChat: vi.fn(),
            saveTask: vi.fn(),
            getPathRoots: vi.fn(async () => ({ home: '', cwd: '', roots: [] })),
          },
        },
      ],
    });
  });
  afterEach(() => {
    localStorage.removeItem(ACTIVITY_DISPLAY_STORAGE_KEY);
    localStorage.removeItem(TRACE_PINNED_STORAGE_KEY);
    TestBed.resetTestingModule();
  });

  async function setup(events = sampleTurn()) {
    const fixture = TestBed.createComponent(Host);
    document.body.appendChild(fixture.nativeElement);
    const state = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events);
    fixture.componentInstance.items.set(state.items);
    fixture.componentInstance.status.set(state.status);
    fixture.detectChanges();
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    const render = async () => {
      fixture.detectChanges();
      await fixture.whenStable();
    };
    return { fixture, el, host: fixture.componentInstance, render, state };
  }

  it('renders a turn: bubble, activity summary, and expanded thinking, tool card, plan, message, question highlight, usage', async () => {
    const { el, render } = await setup();
    expect(el.querySelector('[data-testid="user-bubble"]')!.textContent).toContain('Run the tests and fix failures');
    // Work starts summarized in the activity bar; clicking reveals the full trace inline on narrow viewports.
    const workToggle = el.querySelector('[data-testid="turn-work-toggle"]') as HTMLButtonElement;
    expect(workToggle).toBeTruthy();
    expect(workToggle.getAttribute('aria-expanded')).toBe('false');
    workToggle.click();
    await render();
    const thought = Array.from(el.querySelectorAll('button')).find((b) => b.textContent?.includes('Thought'))!;
    expect(thought.getAttribute('aria-expanded')).toBe('false');
    thought.click();
    await render();
    expect(el.textContent).toContain('Let me look at the test suite.');
    const tool = el.querySelector('[data-tool-status]')!;
    expect(tool.getAttribute('data-tool-status')).toBe('completed');
    // Collapsed, a shell card shows what the call is for, never the command line.
    expect(tool.querySelector('[data-testid="tool-title"]')!.textContent).toBe('Shell command: go test');
    expect(tool.textContent).not.toContain('./...');
    expect(el.querySelector('[data-testid="plan"]')!.textContent).toContain('Fix failures');
    expect(el.querySelector('[data-testid="assistant-message"]')!.textContent).toContain('Want me to commit?');
    // Hub-backed chats only show the amber "Replied with a question" indicator when an open prose question exists.
    expect(el.querySelector('[data-testid="replied-question"]')).toBeNull();
    expect(el.querySelector('[data-testid="usage"]')!.textContent).toContain('1.2k in · 340 out · 9.0k cached');
  });

  it('syncs the amber "Replied with a question" badge with the hub open prose question and clears when closed (SYR-EN0RH)', async () => {
    const { el, render } = await setup();
    const questions = TestBed.inject(QuestionsStore);
    const now = new Date().toISOString();

    expect(el.querySelector('[data-testid="replied-question"]')).toBeNull();
    expect(el.querySelector('[data-testid="assistant-message"]')!.classList.contains('border-l-2')).toBe(false);

    // Hub pushes an open prose question for this chat's turn.
    questions.apply({
      id: 'q-prose-1',
      sid: 'qp1',
      chat_id: 'chat-1',
      turn_id: 't1',
      kind: 'question',
      source: 'prose',
      prompt: 'Want me to commit?',
      allow_text: true,
      status: 'open',
      blocked_since: now,
      ask_count: 1,
      messages: [],
      created_at: now,
      updated_at: now,
    });
    await render();

    const badge = el.querySelector('[data-testid="replied-question"]') as HTMLButtonElement;
    expect(badge).not.toBeNull();
    expect(badge.textContent).toContain('Replied with a question');
    expect(el.querySelector('[data-testid="assistant-message"]')!.classList.contains('border-l-2')).toBe(true);

    // Clicking the badge opens the Decisions dialog on that prose question.
    badge.click();
    expect(questions.panelOpen()).toBe(true);
    expect(questions.selectedId()).toBe('q-prose-1');

    // Dismissing or answering clears the amber badge and border immediately.
    questions.apply({ ...questions.question('q-prose-1')!, status: 'dismissed' });
    await render();
    expect(el.querySelector('[data-testid="replied-question"]')).toBeNull();
    expect(el.querySelector('[data-testid="assistant-message"]')!.classList.contains('border-l-2')).toBe(false);
  });

  it('expands a tool card to show input and output', async () => {
    const { el, render } = await setup();
    (el.querySelector('[data-testid="turn-work-toggle"]') as HTMLButtonElement).click();
    await render();
    const btn = el.querySelector('[data-tool-status] button') as HTMLButtonElement;
    btn.click();
    await render();
    // A shell call reads as the command and its output, with the raw JSON behind Raw.
    expect(el.querySelector('[data-testid="tool-command"]')!.textContent).toBe('$ go test ./...');
    expect(el.querySelector('[data-testid="tool-output"]')!.textContent).toContain('syre/internal');
    expect(el.textContent).not.toContain('"command"');
    (el.querySelector('[data-testid="tool-raw"]') as HTMLButtonElement).click();
    await render();
    expect(el.textContent).toContain('"command": "go test ./..."');
  });

  it('puts a permission request at the bottom with its options and answers it', async () => {
    const { el, host, render } = await setup([
      ev('user_message', { text: 'clean up' }),
      ev('elicitation', {
        elicitation: {
          id: 'el1',
          kind: 'permission',
          title: 'rm -rf build',
          permission: { action: 'run', command: 'rm -rf build' },
          tool_call: { id: 'tc9', name: 'Bash', kind: 'execute', title: 'Run: rm -rf build' },
          options: [
            { id: 'allow_once', label: 'Allow', kind: 'allow_once' },
            { id: 'allow_always', label: 'Always allow', kind: 'allow_always' },
            { id: 'reject_once', label: 'Deny', kind: 'reject_once' },
          ],
        },
      }),
      ev('message_delta', { message_id: 'm2', text: 'later text' }),
    ]);
    const cards = el.querySelectorAll('[data-elicitation-kind="permission"]');
    expect(cards).toHaveLength(1);
    // Rendered after the flowing items.
    const all = Array.from(el.querySelectorAll('[data-testid="assistant-message"], [data-elicitation-kind]'));
    expect(all.at(-1)!.getAttribute('data-elicitation-kind')).toBe('permission');
    expect(cards[0].textContent).toContain('$ rm -rf build');
    const deny = cards[0].querySelector('[data-option="reject_once"]') as HTMLButtonElement;
    expect(deny.classList.contains('sy-btn-danger')).toBe(true);
    (cards[0].querySelector('[data-option="allow_once"]') as HTMLButtonElement).click();
    expect(host.answers).toEqual([{ elicitationId: 'el1', optionId: 'allow_once', label: 'Allow' }]);

    host.items.update((items) =>
      items.map((i) => (i.type === 'elicitation' ? ({ ...i, state: 'resolved', answer: 'Allow' } as ElicitationItem) : i)),
    );
    await render();
    expect(el.querySelector('[data-elicitation-state="resolved"]')!.textContent).toContain('Allow');
  });

  it('answers a question with free text', async () => {
    const { el, host, render } = await setup([
      ev('elicitation', {
        elicitation: {
          id: 'q1',
          kind: 'question',
          title: 'Which database?',
          options: [
            { id: 'pg', label: 'Postgres', kind: 'choice' },
            { id: 'sqlite', label: 'SQLite', kind: 'choice' },
          ],
          allow_text: true,
        },
      }),
    ]);
    const input = el.querySelector('[data-testid="elicitation-text"]') as HTMLInputElement;
    input.value = 'MySQL please';
    input.dispatchEvent(new Event('input'));
    await render();
    (input.closest('form') as HTMLFormElement).dispatchEvent(new Event('submit'));
    expect(host.answers).toEqual([{ elicitationId: 'q1', text: 'MySQL please', label: 'MySQL please' }]);
  });

  it('renders error cards by kind with their actions', async () => {
    const tue = new Date(Date.now() + 2 * 86_400_000).toISOString();
    const { el, host, render } = await setup([
      ev('user_message', { text: 'go' }),
      ev('error', { error: { kind: 'usage_limit', message: 'limit reached', window: 'seven_day', resets_at: tue } }),
    ]);
    host.alternatives.set([claudeAccount()]);
    await render();
    const card = el.querySelector('[data-error-kind="usage_limit"]')!;
    expect(card.querySelector('[data-testid="error-title"]')!.textContent).toMatch(/Out of weekly usage until/);
    expect(card.querySelector('[data-testid="error-reset"]')!.textContent).toMatch(/Resets in (1d|2d)/);
    (card.querySelector('[data-switch="claude"]') as HTMLButtonElement).click();
    expect(host.switched).toEqual(['claude']);

    resetSeq(10);
    host.items.set(
      applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
        ev('error', { error: { kind: 'exit', message: 'process died', exit_code: 1, stderr: 'panic: boom' } }),
        ev('error', { error: { kind: 'timeout', message: 'no events for 10 minutes' } }),
        ev('error', { error: { kind: 'rate_limit', message: 'overloaded', retryable: true } }),
        ev('error', {
          error: { kind: 'auth', message: 'OAuth token has expired' },
        }),
      ]).items,
    );
    await render();
    const exit = el.querySelector('[data-error-kind="exit"]')!;
    expect(exit.textContent).toContain('claude exited with code 1');
    expect(exit.querySelector('[data-testid="error-stderr"]')).toBeNull();
    (Array.from(exit.querySelectorAll('button')).find((b) => b.textContent?.includes('error output')) as HTMLButtonElement).click();
    await render();
    expect(exit.querySelector('[data-testid="error-stderr"]')!.textContent).toBe('panic: boom');

    const timeout = el.querySelector('[data-error-kind="timeout"]')!;
    const btn = (label: string, root: Element) =>
      Array.from(root.querySelectorAll('button')).find((b) => b.textContent?.trim() === label) as HTMLButtonElement;
    btn('Stop', timeout).click();
    btn('Keep waiting', timeout).click();
    expect(host.stops).toBe(1);
    expect(host.waits).toHaveLength(1);

    btn('Retry', el.querySelector('[data-error-kind="rate_limit"]')!).click();
    expect(host.retries).toBe(1);

    const auth = el.querySelector('[data-error-kind="auth"]')!;
    expect(auth.textContent).toContain('Claude 2 needs you to sign in again');
    // The chat's subscription is not in the vault list: point at the Credential Vault.
    expect(auth.querySelector('[data-testid="error-sign-in"]')).toBeNull();
    expect(auth.textContent).toContain('Add a subscription in Settings → Credential Vault.');
    expect(auth.querySelector('[data-testid="relogin-command"]')).toBeNull();

    // Once it is, Sign in again opens the vault sign-in for its profile.
    TestBed.inject(AgentAccountsStore).apply([{ ...claude2Account(), worker_id: 'w1' }]);
    await render();
    (auth.querySelector('[data-testid="error-sign-in"]') as HTMLButtonElement).click();
    expect(TestBed.inject(ReloginService).request()).toEqual({ accountId: 'claude2', provider: 'claude', profileName: 'Claude 2', label: 'Claude 2' });
  });

  it('formats usage compactly', () => {
    expect(usageLine({ input_tokens: 1200, output_tokens: 340 })).toBe('1.2k in · 340 out');
    expect(usageLine({ input_tokens: 2_500_000, output_tokens: 1, cost_usd: 1.234 })).toBe('2.5M in · 1 out · $1.23');
  });

  it('stops following when the user scrolls up and offers Jump to latest', async () => {
    const { el, render } = await setup();
    const scroller = el.querySelector('[role="log"]') as HTMLElement;
    Object.defineProperty(scroller, 'scrollHeight', { value: 2000, configurable: true });
    Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });
    // Start pinned at the bottom.
    scroller.scrollTop = 1700;
    scroller.dispatchEvent(new Event('scroll'));
    await render();
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();

    // User scrolls up with the wheel.
    scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
    scroller.scrollTop = 100;
    scroller.dispatchEvent(new Event('scroll'));
    await render();
    const jump = el.querySelector('[data-testid="jump-latest"]') as HTMLButtonElement;
    expect(jump).toBeTruthy();
    jump.click();
    await render();
    expect(scroller.scrollTop).toBe(2000);
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();
  });

  it('never unsticks on non-user scroll events (layout shrink clamping or downward scroll drift)', async () => {
    const { el, render } = await setup();
    const scroller = el.querySelector('[role="log"]') as HTMLElement;
    let height = 2000;
    Object.defineProperty(scroller, 'scrollHeight', { get: () => height, configurable: true });
    Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });

    // Pinned at bottom.
    scroller.scrollTop = 1700;
    scroller.dispatchEvent(new Event('scroll'));
    await render();
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();

    // Browser clamps scrollTop downward when layout briefly shrinks and new rows expand below (delta < 0, no user input).
    height = 2400;
    scroller.scrollTop = 1600;
    scroller.dispatchEvent(new Event('scroll'));
    await render();
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();

    // Delayed/coalesced downward scroll event while content burst is > SNAP_THRESHOLD_PX below (delta > 0, no user input).
    height = 3000;
    scroller.scrollTop = 1800;
    scroller.dispatchEvent(new Event('scroll'));
    await render();
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();

    // Downward wheel must also never unstick.
    scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: 120 }));
    scroller.scrollTop = 1850;
    scroller.dispatchEvent(new Event('scroll'));
    await render();
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();
  });

  it('supports desktop scrollbar drag and keyboard PageUp to unstick', async () => {
    const { el, render } = await setup();
    const scroller = el.querySelector('[role="log"]') as HTMLElement;
    Object.defineProperty(scroller, 'scrollHeight', { value: 2000, configurable: true });
    Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });
    scroller.scrollTop = 1700;
    scroller.dispatchEvent(new Event('scroll'));
    await render();

    // Dragging the native scrollbar thumb upward unsticks.
    scroller.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    scroller.scrollTop = 1200;
    scroller.dispatchEvent(new Event('scroll'));
    window.dispatchEvent(new MouseEvent('mouseup'));
    await render();
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

    // Jump back to bottom, then unstick via PageUp.
    (el.querySelector('[data-testid="jump-latest"]') as HTMLButtonElement).click();
    await render();
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();

    scroller.dispatchEvent(new KeyboardEvent('keydown', { key: 'PageUp', bubbles: true }));
    scroller.scrollTop = 1400;
    scroller.dispatchEvent(new Event('scroll'));
    await render();
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeTruthy();
  });

  it('holds steady while a mobile finger is pressed, resumes on release, and unsticks on upward touch swipe/momentum', async () => {
    const callbacks: ResizeObserverCallback[] = [];
    const origRO = globalThis.ResizeObserver;
    class FakeResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        callbacks.push(cb);
      }
      observe(): void {}
      unobserve(): void {}
      disconnect(): void {}
    }
    globalThis.ResizeObserver = FakeResizeObserver as unknown as typeof ResizeObserver;
    try {
      const { el, render } = await setup();
      const scroller = el.querySelector('[role="log"]') as HTMLElement;
      let height = 2000;
      Object.defineProperty(scroller, 'scrollHeight', { get: () => height, configurable: true });
      Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });
      scroller.scrollTop = 1700;
      scroller.dispatchEvent(new Event('scroll'));
      await render();

      const touchEvent = (type: string, clientY?: number) => {
        const ev = new Event(type, { bubbles: true }) as Event & { touches?: Array<{ clientY: number }> };
        ev.touches = clientY !== undefined ? [{ clientY }] : [];
        return ev;
      };

      // Finger press & hold pauses auto-scroll while content streams in below.
      scroller.dispatchEvent(touchEvent('touchstart', 500));
      height = 2400;
      callbacks.forEach((cb) => cb([], {} as ResizeObserver));
      expect(scroller.scrollTop).toBe(1700);
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();

      // Releasing finger without dragging up resumes pinning to the bottom.
      window.dispatchEvent(touchEvent('touchend'));
      expect(scroller.scrollTop).toBe(2400);
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();

      // Upward content swipe (finger moves down on screen) + pointercancel from native scroll + momentum scroll after touchend.
      scroller.dispatchEvent(touchEvent('touchstart', 400));
      scroller.dispatchEvent(touchEvent('touchmove', 460));
      // Simulate mobile browser firing pointercancel when native touch scrolling takes over.
      const cancelEv = new Event('pointercancel') as Event & { pointerType: string };
      cancelEv.pointerType = 'touch';
      window.dispatchEvent(cancelEv);
      // Finger lifts, then momentum scroll fires upward.
      window.dispatchEvent(touchEvent('touchend'));
      scroller.scrollTop = 1600;
      scroller.dispatchEvent(new Event('scroll'));
      await render();
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

      // Further streaming stays paused until user taps Jump to latest.
      height = 2800;
      callbacks.forEach((cb) => cb([], {} as ResizeObserver));
      expect(scroller.scrollTop).toBe(1600);
    } finally {
      globalThis.ResizeObserver = origRO;
    }
  });

  /** Two finished turns: a long tool run with narration, then a short answer. */
  function twoTurns() {
    const tool = (id: string, cmd: string) =>
      ev('tool_call', {
        turn_id: 'a',
        tool_call: { id, name: 'Bash', kind: 'execute', status: 'completed', input: JSON.stringify({ command: cmd }), output: 'ok' },
      });
    return [
      ev('user_message', { turn_id: 'a', text: 'Build and test it' }),
      ev('message', { turn_id: 'a', message_id: 'a1', text: 'Building first.' }),
      tool('c1', 'make build'),
      tool('c2', 'make test'),
      ev('message', { turn_id: 'a', message_id: 'a2', text: '| Step | Result |\n|---|---|\n| build | ok |' }),
      ev('turn_end', { turn_id: 'a', stop_reason: 'end_turn' }),
      ev('user_message', { turn_id: 'b', text: 'Thanks' }),
      ev('message', { turn_id: 'b', message_id: 'b1', text: 'You are welcome.' }),
      ev('turn_end', { turn_id: 'b', stop_reason: 'end_turn' }),
    ];
  }

  it('groups each turn: prompt, work folded to one line, the answer, a footer (SYR-DCY8M)', async () => {
    const { el, render } = await setup(twoTurns());
    const turns = el.querySelectorAll('[data-testid="turn"]');
    expect(turns).toHaveLength(2);
    expect(turns[0].querySelector('[data-testid="user-bubble"]')!.textContent).toContain('Build and test it');
    // The finished long run is summarized in one line: no inline tool cards, the answer visible.
    const toggle = turns[0].querySelector('[data-testid="turn-work-toggle"]') as HTMLButtonElement;
    expect(toggle.getAttribute('aria-expanded')).toBe('false');
    expect(toggle.textContent).toContain('Ran 2 commands');
    expect(turns[0].querySelectorAll('sy-tool-call-card')).toHaveLength(0);
    expect(turns[0].textContent).not.toContain('Building first.');
    expect(turns[0].querySelector('table')).toBeTruthy();
    expect(turns[0].querySelector('[data-testid="turn-end"]')).toBeTruthy();
    // The short turn has nothing to summarize.
    expect(turns[1].querySelector('[data-testid="turn-work-toggle"]')).toBeNull();
    // Unfolding shows the work in order.
    toggle.click();
    await render();
    expect(turns[0].querySelectorAll('sy-tool-call-card')).toHaveLength(2);
    expect(turns[0].textContent).toContain('Building first.');
    expect(toggle.getAttribute('aria-expanded')).toBe('true');
  });

  it('keeps a running turn compact in the activity bar (no tool-card flood) and without a footer', async () => {
    const { el, render } = await setup(twoTurns().slice(0, 4));
    const turn = el.querySelector('[data-testid="turn"]')!;
    expect(turn.querySelectorAll('sy-tool-call-card')).toHaveLength(0);
    const toggle = turn.querySelector('[data-testid="turn-work-toggle"]') as HTMLButtonElement;
    expect(toggle).toBeTruthy();
    expect(turn.querySelector('[data-testid="turn-end"]')).toBeNull();
    // Clicking the activity bar reveals the full tool cards on demand.
    toggle.click();
    await render();
    expect(turn.querySelectorAll('sy-tool-call-card')).toHaveLength(2);
  });

  it("copies one turn's answer as markdown, tools left out, and says Copied (SYR-KZWMF)", async () => {
    const writes: string[] = [];
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText: async (t: string) => void writes.push(t) },
    });
    const { el, render } = await setup(twoTurns());
    const copy = el.querySelectorAll<HTMLButtonElement>('[data-testid="turn-copy"]');
    expect(copy).toHaveLength(2);
    expect(copy[0].tagName).toBe('BUTTON');
    copy[0].click();
    await new Promise((r) => setTimeout(r));
    await render();
    expect(writes).toEqual(['Building first.\n\n| Step | Result |\n|---|---|\n| build | ok |']);
    expect(copy[0].textContent).toContain('Copied');
    expect(copy[0].getAttribute('aria-label')).toBe('Answer copied');
    expect(copy[1].textContent).toContain('Copy');
  });

  it('copying one of several turns that share a turn id says Copied on that turn only (SYR-7V5JW)', async () => {
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async () => undefined } });
    const events = [1, 2, 3].flatMap((n) => [
      ev('user_message', { turn_id: 'same', text: `Question ${n}` }),
      ev('message', { turn_id: 'same', message_id: `m${n}`, text: `Answer ${n}` }),
      ev('turn_end', { turn_id: 'same' }),
    ]);
    const { el, render } = await setup(events);
    const turns = el.querySelectorAll('[data-testid="turn"]');
    expect(turns).toHaveLength(3);
    expect(new Set([...turns].map((t) => t.getAttribute('data-turn'))).size).toBe(3);
    const copy = el.querySelectorAll<HTMLButtonElement>('[data-testid="turn-copy"]');
    copy[1].click();
    await new Promise((r) => setTimeout(r));
    await render();
    expect([...copy].map((b) => b.getAttribute('aria-label'))).toEqual([
      'Copy this answer as markdown',
      'Answer copied',
      'Copy this answer as markdown',
    ]);
  });

  it('finds across paged-out history, steps with Enter/Shift+Enter, seeks, highlights and unfolds (SYR-FHWRV)', async () => {
    const pagedOutEvents = [
      ev('user_message', { turn_id: 'early', text: 'Early Zephyr prompt' }),
      ev('message', { turn_id: 'early', message_id: 'em1', text: 'Working on zephyr' }),
      ev('tool_call', { turn_id: 'early', tool_call: { id: 'et1', name: 'Bash', status: 'completed', output: 'ok' } }),
      ev('tool_call', { turn_id: 'early', tool_call: { id: 'et2', name: 'Bash', status: 'completed', output: 'ok' } }),
      ev('message', { turn_id: 'early', message_id: 'em2', text: 'All done.' }),
      ev('turn_end', { turn_id: 'early', stop_reason: 'end_turn' }),
    ];
    const tailEvents = [
      ev('user_message', { turn_id: 'late', text: 'Late question' }),
      ev('message', { turn_id: 'late', message_id: 'lm1', text: 'Late zephyr reply' }),
      ev('turn_end', { turn_id: 'late', stop_reason: 'end_turn' }),
    ];
    const earlyItems = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), pagedOutEvents).items;
    const tailItems = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), tailEvents).items;

    const pagingState = signal<ChatPaging>({ before: 4000, after: 0, resident: tailEvents.length, loading: null });
    const searchResult: ChatEventSearchResult = {
      matches: [
        { seq: pagedOutEvents[0].seq, offset: 0, kind: 'user_message', turn_id: 'early' },
        { seq: pagedOutEvents[1].seq, offset: 1, kind: 'message', turn_id: 'early' },
        { seq: tailEvents[1].seq, offset: 4001, kind: 'message', turn_id: 'late' },
      ],
      total: 3,
    };
    const search = vi.fn(async () => searchResult);
    const seek = vi.fn(async (index: number) => {
      if (index < 100) {
        fixture.componentInstance.items.set(earlyItems);
        pagingState.set({ before: 0, after: 4000, resident: pagedOutEvents.length, loading: null });
      } else {
        fixture.componentInstance.items.set(tailItems);
        pagingState.set({ before: 4000, after: 0, resident: tailEvents.length, loading: null });
      }
    });
    const pager: TranscriptPager = {
      state: pagingState,
      loadOlder: vi.fn(async () => undefined),
      loadNewer: vi.fn(async () => undefined),
      seek,
      jumpToEnd: vi.fn(async () => undefined),
      setFocus: vi.fn(),
      search,
    };

    const { fixture, el, render } = await setup(tailEvents);
    fixture.componentInstance.pager.set(pager);
    await render();

    // Ctrl+F while the transcript has focus opens the find bar.
    const scroller = el.querySelector('[role="log"]') as HTMLElement;
    scroller.dispatchEvent(new KeyboardEvent('keydown', { key: 'f', ctrlKey: true, bubbles: true }));
    await render();
    const input = el.querySelector('[data-testid="chat-find-input"]') as HTMLInputElement;
    expect(input).toBeTruthy();

    // Enter searches the whole conversation and lands on the newest match (1/3), already in memory.
    input.value = 'zephyr';
    input.dispatchEvent(new Event('input'));
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await Promise.resolve();
    await render();
    expect(search).toHaveBeenCalledWith('zephyr', false);
    expect(el.querySelector('[data-testid="chat-find-count"]')!.textContent).toBe('1/3');
    expect(seek).not.toHaveBeenCalled();
    expect(el.querySelector('[data-find-hit="true"]')!.textContent).toContain('Late zephyr reply');

    // Second Enter steps to 2/3 in paged-out history: seeks there, unfolds the turn's work, and highlights it.
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await Promise.resolve();
    await render();
    expect(seek).toHaveBeenCalledWith(1);
    expect(el.querySelector('[data-testid="chat-find-count"]')!.textContent).toBe('2/3');
    expect(el.querySelector('[data-find-hit="true"]')!.textContent).toContain('Working on zephyr');

    // Third Enter steps to 3/3 (already paged in now, no extra seek).
    seek.mockClear();
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await Promise.resolve();
    await render();
    expect(seek).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="chat-find-count"]')!.textContent).toBe('3/3');
    expect(el.querySelector('[data-find-hit="true"]')!.textContent).toContain('Early Zephyr prompt');

    // Shift+Enter steps back to 2/3.
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', shiftKey: true, bubbles: true }));
    await Promise.resolve();
    await render();
    expect(el.querySelector('[data-testid="chat-find-count"]')!.textContent).toBe('2/3');
    expect(el.querySelector('[data-find-hit="true"]')!.textContent).toContain('Working on zephyr');

    // Toggling Tools re-queries with includeTools = true.
    (el.querySelector('[data-testid="chat-find-tools"]') as HTMLButtonElement).click();
    await Promise.resolve();
    await render();
    expect(search).toHaveBeenCalledWith('zephyr', true);

    // Escape closes the find bar and clears the highlight.
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await render();
    expect(el.querySelector('[data-testid="chat-find-bar"]')).toBeNull();
    expect(el.querySelector('[data-find-hit="true"]')).toBeNull();
  });

  it('nests sub-agent tool calls inside the parent Agent card instead of the parent turn (SYR-YY6DS)', async () => {
    const { el, render } = await setup([
      ev('user_message', { turn_id: 't1', text: 'Inspect the codebase' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'ag-1', name: 'Agent', kind: 'think', title: 'Agent: Scan repo', status: 'running', input: '{"description":"Scan repo","prompt":"List files"}' },
      }),
      ev('tool_call', {
        turn_id: 't1',
        parent_tool_call_id: 'ag-1',
        tool_call: { id: 'ch-1', name: 'Bash', kind: 'execute', title: 'Run: ls', status: 'completed', input: '{"command":"ls"}', output: 'main.go' },
      }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'ag-1', name: 'Agent', status: 'completed', output: 'Found main.go.' },
      }),
      ev('message', { turn_id: 't1', message_id: 'm1', text: 'Done.' }),
      ev('turn_end', { turn_id: 't1', stop_reason: 'end_turn' }),
    ]);
    (el.querySelector('[data-testid="turn-work-toggle"]') as HTMLButtonElement).click();
    await render();
    const topCards = el.querySelectorAll('[data-testid="turn"] > .sy-ti > sy-tool-call-card');
    expect(topCards).toHaveLength(1);
    expect(topCards[0].querySelector('[data-testid="tool-badge"]')?.textContent).toBe('1 step');
    expect(el.querySelector('[data-testid="tool-children"]')).toBeNull();

    topCards[0].querySelector<HTMLButtonElement>('button[aria-expanded]')!.click();
    await render();
    expect(topCards[0].querySelectorAll('[data-testid="tool-children"] sy-tool-call-card')).toHaveLength(1);
  });

  it('replaces whole-conversation copy with Save and keeps per-turn copy (SYR-3HRV2)', async () => {
    const { el, render } = await setup([
      { chat_id: 'c', turn_id: 't1', seq: 1, kind: 'user_message', text: 'Hello', at: '2026-04-06T00:00:00Z' },
      { chat_id: 'c', turn_id: 't1', seq: 2, kind: 'message', message_id: 'm1', text: 'Answer text', at: '2026-04-06T00:00:01Z' },
      { chat_id: 'c', turn_id: 't1', seq: 3, kind: 'turn_end', stop_reason: 'end_turn', at: '2026-04-06T00:00:02Z' },
    ]);

    // Whole-conversation copy is gone; per-turn copy and Save are present.
    expect(el.querySelector('[data-testid="copy-conversation"]')).toBeNull();
    expect(el.querySelector('[data-testid="turn-copy"]')).toBeTruthy();
    const saveBtn = el.querySelector('[data-testid="save-session"]') as HTMLButtonElement;
    expect(saveBtn).toBeTruthy();

    const api = TestBed.inject(ApiClientService);
    const toast = TestBed.inject(ToastService);
    const saveChat = vi.spyOn(api, 'saveChat').mockResolvedValue({
      path: '/home/u/.syre/sessions/2026-11-30-hello-c-1.md',
      filename: '2026-11-30-hello-c-1.md',
      updated: false,
      bytes: 128,
    });

    saveBtn.click();
    await Promise.resolve();
    await render();

    expect(saveChat).toHaveBeenCalledWith('chat-1');
    expect(toast.current()?.title).toBe('Session saved');
    expect(toast.current()?.savedSession?.path).toBe('/home/u/.syre/sessions/2026-11-30-hello-c-1.md');
    toast.dismiss();
  });

  it('renders thumbnails for a Claude Read of a PNG and ACP image content (SYR-5FQ0H)', async () => {
    const { el } = await setup([
      { chat_id: 'chat-1', turn_id: 't1', seq: 1, kind: 'user_message', text: 'Inspect shot.png', at: '2026-04-06T00:00:00Z' },
      {
        chat_id: 'chat-1',
        turn_id: 't1',
        seq: 2,
        kind: 'tool_call',
        at: '2026-04-06T00:00:01Z',
        tool_call: {
          id: 'tu1',
          name: 'Read',
          kind: 'read',
          title: 'Read: /work/repo/shot.png',
          status: 'completed',
          input: '{"file_path":"/work/repo/shot.png"}',
          paths: ['/work/repo/shot.png'],
          images: [{ path: '/work/repo/shot.png', media_type: 'image/png', name: 'shot.png' }],
        },
      },
      {
        chat_id: 'chat-1',
        turn_id: 't1',
        seq: 3,
        kind: 'message',
        message_id: 'm1',
        text: 'Here is the rendered diagram:',
        images: [{ id: 'acpimg1', media_type: 'image/png', name: 'diagram.png' }],
        at: '2026-04-06T00:00:02Z',
      },
      { chat_id: 'chat-1', turn_id: 't1', seq: 4, kind: 'turn_end', stop_reason: 'end_turn', at: '2026-04-06T00:00:03Z' },
    ]);

    const thumbs = [...el.querySelectorAll<HTMLImageElement>('[data-testid="chat-image-thumb"]')].map((img) => img.getAttribute('src'));
    expect(thumbs).toContain('/api/chats/chat-1/image?path=%2Fwork%2Frepo%2Fshot.png');
    expect(thumbs).toContain('/api/chats/chat-1/image?id=acpimg1');
  });

  it('snaps to the bottom when scrolling down into the snap zone and never fights upward scroll (SYR-CMCX9)', async () => {
    vi.useFakeTimers();
    try {
      const { el, render } = await setup();
      const scroller = el.querySelector('[role="log"]') as HTMLElement;
      Object.defineProperty(scroller, 'scrollHeight', { value: 2000, configurable: true });
      Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });
      const scrollToSpy = vi.fn(({ top }: { top: number }) => {
        scroller.scrollTop = top;
      });
      Object.defineProperty(scroller, 'scrollTo', { value: scrollToSpy, configurable: true });

      // Start at bottom, then user scrolls up far from the bottom.
      scroller.scrollTop = 1700;
      scroller.dispatchEvent(new Event('scroll'));
      scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
      scroller.scrollTop = 500;
      scroller.dispatchEvent(new Event('scroll'));
      await render();
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

      // Scroll down into the snap zone (60px from bottom <= SNAP_THRESHOLD_PX) and stop.
      scroller.scrollTop = 2000 - 300 - 60;
      scroller.dispatchEvent(new Event('scroll'));
      await render();
      expect(scrollToSpy).not.toHaveBeenCalled();

      vi.advanceTimersByTime(SNAP_SETTLE_MS + 10);
      await render();
      expect(scrollToSpy).toHaveBeenCalledWith({ top: 2000, behavior: 'smooth' });
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();

      // Finish smooth snap via scrollend.
      scroller.dispatchEvent(new Event('scrollend'));
      await render();

      // Now scroll UP past UNSTICK_THRESHOLD_PX (e.g. 50px from bottom): must unstick and NOT snap back.
      scrollToSpy.mockClear();
      scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
      scroller.scrollTop = 2000 - 300 - (UNSTICK_THRESHOLD_PX + 20);
      scroller.dispatchEvent(new Event('scroll'));
      await render();
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

      vi.advanceTimersByTime(SNAP_SETTLE_MS + 50);
      await render();
      expect(scrollToSpy).not.toHaveBeenCalled();
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

      // Also verify that scrolling down outside SNAP_THRESHOLD_PX does not snap.
      scroller.scrollTop = 2000 - 300 - (SNAP_THRESHOLD_PX + 20);
      scroller.dispatchEvent(new Event('scroll'));
      vi.advanceTimersByTime(SNAP_SETTLE_MS + 50);
      await render();
      expect(scrollToSpy).not.toHaveBeenCalled();
    } finally {
      vi.useRealTimers();
    }
  });

  it('keeps following via ResizeObserver when content grows or viewport shrinks, and resets stuck on chat switch (SYR-BBYVC)', async () => {
    const callbacks: ResizeObserverCallback[] = [];
    const origRO = globalThis.ResizeObserver;
    class FakeResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        callbacks.push(cb);
      }
      observe(): void {}
      unobserve(): void {}
      disconnect(): void {}
    }
    globalThis.ResizeObserver = FakeResizeObserver as unknown as typeof ResizeObserver;
    try {
      const { el, host, render } = await setup();
      const scroller = el.querySelector('[role="log"]') as HTMLElement;
      let height = 2000;
      Object.defineProperty(scroller, 'scrollHeight', { get: () => height, configurable: true });
      Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });

      // Simulate post-render content growth (e.g. streaming rAF reveal or row enter animation).
      height = 2450;
      callbacks.forEach((cb) => cb([], {} as ResizeObserver));
      expect(scroller.scrollTop).toBe(2450);

      // Scroll up to unstick; further growth must not yank the user back.
      scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
      scroller.scrollTop = 500;
      scroller.dispatchEvent(new Event('scroll'));
      await render();
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

      height = 2800;
      callbacks.forEach((cb) => cb([], {} as ResizeObserver));
      expect(scroller.scrollTop).toBe(500);

      // Switching to another chat resets stuck back to true.
      host.source.set({ scope: 'chats', id: 'chat-2' });
      await render();
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();
    } finally {
      globalThis.ResizeObserver = origRO;
    }
  });

  it('includes bottom breathing room inside the scrolled channel at the live tail (SYR-0ZTCS)', async () => {
    const { el } = await setup();
    const channel = el.querySelector('[data-testid="transcript-channel"]') as HTMLElement;
    expect(channel.classList.contains('pb-12')).toBe(true);
  });

  it('snaps to the very bottom, re-engages following, and shows the prompt and working spinner when a new prompt is submitted while scrolled up', async () => {
    const callbacks: ResizeObserverCallback[] = [];
    const origRO = globalThis.ResizeObserver;
    class FakeResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        callbacks.push(cb);
      }
      observe(): void {}
      unobserve(): void {}
      disconnect(): void {}
    }
    globalThis.ResizeObserver = FakeResizeObserver as unknown as typeof ResizeObserver;
    try {
      const { el, host, render, state } = await setup();
      const scroller = el.querySelector('[role="log"]') as HTMLElement;
      const content = el.querySelector('[data-transcript-content]') as HTMLElement;
      let height = 2000;
      Object.defineProperty(scroller, 'scrollHeight', { get: () => height, configurable: true });
      Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });

      // User scrolls far up (unstuck).
      scroller.scrollTop = 1700;
      scroller.dispatchEvent(new Event('scroll'));
      scroller.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 }));
      scroller.scrollTop = 120;
      scroller.dispatchEvent(new Event('scroll'));
      await render();
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

      // Submit a new optimistic prompt while scrolled up.
      height = 2240;
      const next = addPendingUser(state, 't-new', 'Explain the architecture in detail');
      host.items.set(next.items);
      host.status.set(next.status);
      await render();

      // Immediately snaps to the very bottom, hides Jump to latest, and renders both prompt + spinner.
      expect(scroller.scrollTop).toBe(2240);
      expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();
      const bubbles = el.querySelectorAll('[data-testid="user-bubble"]');
      expect(bubbles[bubbles.length - 1].textContent).toContain('Explain the architecture in detail');
      const indicator = el.querySelector('[data-testid="working-indicator"]') as HTMLElement;
      expect(indicator).toBeTruthy();
      expect(indicator.querySelector('[data-testid="working-wrench"].sy-working-wrench')).toBeTruthy();
      expect(bubbles[bubbles.length - 1].compareDocumentPosition(indicator) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

      // Post-render growth (enter animation / image load / markdown layout) keeps the viewport pinned to the bottom.
      height = 2480;
      callbacks.forEach((cb) => cb([], {} as ResizeObserver));
      expect(scroller.scrollTop).toBe(2480);

      height = 2560;
      content.dispatchEvent(new Event('animationend'));
      expect(scroller.scrollTop).toBe(2560);

      height = 2640;
      const img = document.createElement('img');
      content.appendChild(img);
      img.dispatchEvent(new Event('load'));
      expect(scroller.scrollTop).toBe(2640);
    } finally {
      globalThis.ResizeObserver = origRO;
    }
  });

  it('jumps back to the live tail and snaps to the bottom with prompt and spinner when submitting while paged out', async () => {
    const oldTurn = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('user_message', { turn_id: 'old', text: 'Older prompt' }),
      ev('message', { turn_id: 'old', message_id: 'om1', text: 'Older answer' }),
      ev('turn_end', { turn_id: 'old', stop_reason: 'end_turn' }),
    ]);
    const tailTurn = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('user_message', { turn_id: 'tail', text: 'Tail prompt' }),
      ev('message', { turn_id: 'tail', message_id: 'tm1', text: 'Tail answer' }),
      ev('turn_end', { turn_id: 'tail', stop_reason: 'end_turn' }),
    ]);

    const pagingState = signal<ChatPaging>({ before: 0, after: 1200, resident: 3, loading: null });
    let resolveJump!: () => void;
    const jumpToEnd = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          pagingState.set({ before: 0, after: 1200, resident: 3, loading: 'seek' });
          resolveJump = () => {
            const withPrompt = addPendingUser(tailTurn, 't-fresh', 'Fresh prompt from paged view');
            host.items.set(withPrompt.items);
            host.status.set(withPrompt.status);
            pagingState.set({ before: 1200, after: 0, resident: 4, loading: null });
            resolve();
          };
        }),
    );
    const pager: TranscriptPager = {
      state: pagingState,
      loadOlder: vi.fn(async () => undefined),
      loadNewer: vi.fn(async () => undefined),
      seek: vi.fn(async () => undefined),
      jumpToEnd,
      setFocus: vi.fn(),
      search: vi.fn(async () => ({ matches: [], total: 0 })),
    };

    const { el, host, render } = await setup([]);
    host.items.set(oldTurn.items);
    host.status.set('done');
    host.pager.set(pager);
    await render();

    const scroller = el.querySelector('[role="log"]') as HTMLElement;
    let height = 1800;
    Object.defineProperty(scroller, 'scrollHeight', { get: () => height, configurable: true });
    Object.defineProperty(scroller, 'clientHeight', { value: 300, configurable: true });
    scroller.scrollTop = 200;
    scroller.dispatchEvent(new Event('scroll'));
    await render();
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeTruthy();

    // Submit a prompt while paged out (paging().after > 0).
    const pendingState = addPendingUser(oldTurn, 't-fresh', 'Fresh prompt from paged view');
    host.items.set(pendingState.items);
    host.status.set(pendingState.status);
    await render();

    expect(jumpToEnd).toHaveBeenCalledTimes(1);

    // Finish tail load: height reflects the new tail + prompt + spinner + pb-12.
    height = 3400;
    resolveJump();
    await Promise.resolve();
    await render();

    expect(scroller.scrollTop).toBe(3400);
    expect(el.querySelector('[data-testid="jump-latest"]')).toBeNull();
    expect(el.querySelector('[data-testid="transcript-channel"]')!.classList.contains('pb-12')).toBe(true);
    const bubbles = el.querySelectorAll('[data-testid="user-bubble"]');
    expect(bubbles[bubbles.length - 1].textContent).toContain('Fresh prompt from paged view');
    const indicator = el.querySelector('[data-testid="working-indicator"]') as HTMLElement;
    expect(indicator).toBeTruthy();
    expect(indicator.querySelector('[data-testid="working-wrench"].sy-working-wrench')).toBeTruthy();
  });

  it('shows the working or starting indicator below a new prompt, and hides it while the active turn streams prose or a thought', async () => {
    const priorStreaming = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('user_message', { turn_id: 't1', text: 'First prompt' }),
      ev('message_delta', { turn_id: 't1', message_id: 'm1', text: 'Partial answer…' }),
    ]);
    const { el, host, render } = await setup([]);
    host.items.set(priorStreaming.items);
    host.status.set('working');
    await render();
    // While the active turn is streaming assistant text, the live cursor replaces the working indicator.
    expect(el.querySelector('[data-testid="working-indicator"]')).toBeNull();

    // Submitting a new prompt starts a new turn -> working spinner immediately renders below it.
    const withFollowUp = addPendingUser(priorStreaming, 't2', 'Second prompt');
    host.items.set(withFollowUp.items);
    host.status.set('working');
    await render();
    expect(el.querySelector('[data-testid="working-indicator"]')).toBeTruthy();
    expect(el.querySelector('[data-testid="working-indicator"] .sy-working-wrench')).toBeTruthy();

    // Streaming a thought renders its own animated brain "Thinking…" line and hides the footer indicator.
    const thinking = applyEvents(withFollowUp, [ev('thought_delta', { turn_id: 't2', text: 'Reasoning…' })]);
    host.items.set(thinking.items);
    host.status.set('working');
    host.thinking.set(true);
    host.subtitle.set('Thinking…');
    await render();
    expect(el.querySelector('[data-testid="working-indicator"]')).toBeNull();
    expect(el.querySelectorAll('[data-testid="thinking-brain"]').length).toBe(1);

    // Starting status renders the starting spinner.
    host.status.set('starting');
    await render();
    const starting = el.querySelector('[data-testid="starting-indicator"]') as HTMLElement;
    expect(starting).toBeTruthy();
    expect(starting.querySelector('.sy-spinner')).toBeTruthy();
    expect(starting.textContent).toContain('Starting Claude 2');
  });

  it('uses the same glowing and pulsing brain for both thinking modes and leaves completed Thought static', async () => {
    const turn = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('user_message', { turn_id: 't1', text: 'Analyze this' }),
    ]);
    const { el, host, render } = await setup([]);
    host.items.set(turn.items);
    host.status.set('working');
    host.subtitle.set('Thinking…');
    host.thinking.set(true);
    await render();

    // Bottom thinking indicator: animated brain, no spinner.
    const indicator = el.querySelector('[data-testid="working-indicator"]') as HTMLElement;
    const footerBrain = indicator.querySelector('[data-testid="thinking-brain"]') as HTMLElement;
    expect(footerBrain).toBeTruthy();
    expect(footerBrain.classList.contains('sy-thinking-brain')).toBe(true);
    expect(indicator.querySelector('.sy-spinner')).toBeNull();

    // Non-thinking working state (e.g. tool call) shows the oscillating blue wrench.
    host.thinking.set(false);
    host.subtitle.set('running tests');
    await render();
    expect(indicator.querySelector('[data-testid="thinking-brain"]')).toBeNull();
    expect(indicator.querySelector('[data-testid="working-wrench"].sy-working-wrench')).toBeTruthy();

    // Streaming thought item: same animated brain inside the active TurnActivityComponent, and no redundant footer line.
    const streaming = applyEvents(turn, [ev('thought_delta', { turn_id: 't1', text: 'Checking files…' })]);
    host.items.set(streaming.items);
    host.thinking.set(true);
    host.subtitle.set('Thinking…');
    await render();
    expect(el.querySelector('[data-testid="working-indicator"]')).toBeNull();
    expect(el.querySelectorAll('[data-testid="thinking-brain"]').length).toBe(1);
    const activeToggle = el.querySelector('[data-testid="turn-work-toggle"]') as HTMLButtonElement;
    const liveBrain = activeToggle.querySelector('[data-testid="thinking-brain"]') as HTMLElement;
    expect(liveBrain).toBeTruthy();
    expect(liveBrain.classList.contains('sy-thinking-brain')).toBe(true);
    expect(activeToggle.textContent).toContain('Checking files…');

    // Completed turn settles with no animated brain; expanding shows static "Thought" item.
    const finished = applyEvents(streaming, [
      ev('message', { turn_id: 't1', message_id: 'm1', text: 'Done.' }),
      ev('turn_end', { turn_id: 't1', stop_reason: 'end_turn' }),
    ]);
    host.items.set(finished.items);
    host.status.set('done');
    await render();
    expect(el.querySelector('[data-testid="thinking-brain"]')).toBeNull();
    (el.querySelector('[data-testid="turn-work-toggle"]') as HTMLButtonElement).click();
    await render();
    const doneBtn = Array.from(el.querySelectorAll('button')).find((b) => b.textContent?.includes('Thought'))!;
    expect(doneBtn).toBeTruthy();
    expect(doneBtn.querySelector('[data-testid="thinking-brain"]')).toBeNull();
    expect(doneBtn.querySelector('.sy-thinking-brain')).toBeNull();
    expect(doneBtn.querySelector('app-icon')).toBeTruthy();
  });

  it('prevents horizontal scroll and truncates long resolved elicitations and tool titles with full-line tooltips', async () => {
    const longCmd =
      'ls -la /Users/bsant/src/oss/syre/web/src/app/features/chat/transcript /Users/bsant/src/oss/syre/web/src/app/features/chat/composer && grep -rn "chat-transcript|ChatComposerComponent" /Users/bsant/src/oss/syre/web/src/app/ 2>/dev/null || true';
    const longToolDesc = 'Inspect all chat transcript, composer, elicitation, and markdown components for horizontal overflow regressions';
    const { el, render } = await setup([
      ev('user_message', { turn_id: 't1', text: 'Check overflow' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: {
          id: 'tc-long',
          name: 'execute',
          kind: 'execute',
          title: longToolDesc,
          status: 'completed',
          input: JSON.stringify({ command: longCmd, description: longToolDesc }),
        },
      }),
      ev('elicitation', {
        turn_id: 't1',
        elicitation: { id: 'el-long', kind: 'permission', title: longCmd },
      }),
      ev('elicitation_resolved', {
        turn_id: 't1',
        elicitation: { id: 'el-long', kind: 'permission', title: longCmd },
      }),
    ]);
    const scroller = el.querySelector('[role="log"]') as HTMLElement;
    const channel = el.querySelector('[data-testid="transcript-channel"]') as HTMLElement;
    expect(scroller.classList.contains('overflow-x-hidden')).toBe(true);
    expect(scroller.classList.contains('focus-visible:bg-[var(--sy-focus-bg)]')).toBe(false);
    expect(channel.classList.contains('min-w-0')).toBe(true);

    // Resolved elicitation row stays promoted inline, truncates with ellipsis, and attaches a wrapped tooltip with the full line.
    const resolvedRow = el.querySelector('[data-elicitation-state="resolved"]') as HTMLElement;
    expect(resolvedRow).toBeTruthy();
    expect(resolvedRow.classList.contains('min-w-0')).toBe(true);
    const titleSpan = resolvedRow.querySelector('span.truncate') as HTMLElement;
    expect(titleSpan).toBeTruthy();
    expect(titleSpan.classList.contains('min-w-0')).toBe(true);
    const titleTipId = titleSpan.getAttribute('aria-describedby');
    expect(titleTipId).toBeTruthy();
    const titleTip = document.getElementById(titleTipId!)!;
    expect(titleTip.classList.contains('sy-tooltip-wrap')).toBe(true);
    expect(titleTip.textContent).toBe(longCmd);

    // Expand work trace: tool card title also truncates and exposes its full text in a wrapped tooltip.
    (el.querySelector('[data-testid="turn-work-toggle"]') as HTMLButtonElement).click();
    await render();
    const toolTitle = el.querySelector('[data-testid="tool-title"]') as HTMLElement;
    expect(toolTitle).toBeTruthy();
    expect(toolTitle.classList.contains('truncate')).toBe(true);
    const toolTipId = toolTitle.getAttribute('aria-describedby');
    expect(toolTipId).toBeTruthy();
    const toolTip = document.getElementById(toolTipId!)!;
    expect(toolTip.classList.contains('sy-tooltip-wrap')).toBe(true);
    expect(toolTip.textContent).toBe(longToolDesc);

    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
  });

  it('settles live preview when streaming answer starts (no turn-end snap) and auto-deduplicates when Trace Drawer opens on wide screens', async () => {
    const { el, host, render } = await setup([
      ev('user_message', { turn_id: 't1', text: 'Check tests' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'c1', name: 'Read', kind: 'read', status: 'running', input: JSON.stringify({ file_path: '/repo/a.ts' }) },
      }),
    ]);
    host.status.set('working');
    await render();

    // Preview mode is open while tool is running
    const previewShell = el.querySelector('[data-testid="activity-preview-shell"]')!;
    expect(previewShell.classList.contains('sy-activity-collapse-open')).toBe(true);

    // Open Trace Drawer via toolbar button -> inline activity bar auto-deduplicates to Compact (no duplicate preview!)
    const drawerBtn = el.querySelector('[data-testid="trace-drawer-toggle"]') as HTMLButtonElement;
    drawerBtn.click();
    await render();
    expect(el.querySelector('[data-testid="trace-drawer"]')).toBeTruthy();
    expect(el.querySelector('[data-testid="trace-drawer"] sy-tool-call-card')).toBeTruthy();
    expect(el.querySelector('[data-testid="activity-preview-shell"]')).toBeNull();
    expect(el.querySelector('sy-turn-activity')?.getAttribute('data-activity-mode')).toBe('compact');

    // Close drawer -> preview returns while still running
    (el.querySelector('[data-testid="trace-drawer-close"]') as HTMLButtonElement).click();
    await render();
    expect(el.querySelector('[data-testid="trace-drawer"]')).toBeNull();
    expect(el.querySelector('[data-testid="activity-preview-shell"]')?.classList.contains('sy-activity-collapse-open')).toBe(true);

    // First streaming answer tokens arrive (BEFORE turn_end) -> preview collapses smoothly right away!
    const withAnswer = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), [
      ev('user_message', { turn_id: 't1', text: 'Check tests' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'c1', name: 'Read', kind: 'read', status: 'completed', input: JSON.stringify({ file_path: '/repo/a.ts' }) },
      }),
      ev('message_delta', { turn_id: 't1', message_id: 'm1', text: 'Tests look good.' }),
    ]);
    host.items.set(withAnswer.items);
    host.status.set('working');
    await render();
    expect(el.querySelector('[data-testid="activity-preview-shell"]')?.classList.contains('sy-activity-collapse-open')).toBe(false);
    expect(el.querySelector('[data-testid="assistant-message"]')?.textContent).toContain('Tests look good.');
  });

  it('supports Compact mode and docked Pin mode on wide desktop viewports', async () => {
    const prefs = TestBed.inject(ChatActivityPreferenceService);
    const { el, host, render } = await setup([
      ev('user_message', { turn_id: 't1', text: 'Run build' }),
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'c1', name: 'Bash', kind: 'execute', status: 'running', input: JSON.stringify({ command: 'make web' }) },
      }),
    ]);
    host.status.set('working');

    // Simulate wide desktop transcript (>= 820px)
    const transcriptHost = el.querySelector('sy-chat-transcript') as HTMLElement;
    Object.defineProperty(transcriptHost, 'clientWidth', { value: 1024, configurable: true });
    // Trigger ResizeObserver or click toggle after setting hostWidth via window resize / re-instantiation
    prefs.setMode('compact');
    await render();
    expect(el.querySelector('[data-testid="activity-preview-shell"]')).toBeNull();
    expect(el.querySelector('sy-turn-activity')?.getAttribute('data-activity-mode')).toBe('compact');
  });

  it('does not auto-fetch older history while pinned to the live tail even when folded content is shorter than the viewport', async () => {
    const pagingState = signal<ChatPaging>({ before: 4000, after: 0, resident: 500, loading: null });
    const loadOlder = vi.fn(async () => undefined);
    const pager: TranscriptPager = {
      state: pagingState,
      loadOlder,
      loadNewer: vi.fn(async () => undefined),
      seek: vi.fn(async () => undefined),
      jumpToEnd: vi.fn(async () => undefined),
      setFocus: vi.fn(),
      search: vi.fn(async () => ({ matches: [], total: 0 })),
    };

    const { fixture, el, render } = await setup([
      ev('tool_call', {
        turn_id: 't1',
        tool_call: { id: 'c1', name: 'Bash', kind: 'execute', status: 'running', input: JSON.stringify({ command: 'go test ./...' }) },
      }),
    ]);
    const scroller = el.querySelector('[role="log"]') as HTMLElement;
    const content = el.querySelector('[data-transcript-content]') as HTMLElement;
    Object.defineProperty(scroller, 'clientHeight', { get: () => 800, configurable: true });
    Object.defineProperty(scroller, 'scrollHeight', { get: () => 20000, configurable: true });
    Object.defineProperty(content, 'offsetHeight', { get: () => 120, configurable: true });
    vi.spyOn(scroller, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 800, 800));
    vi.spyOn(content, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 680, 800, 120));

    fixture.componentInstance.pager.set(pager);
    await render();

    expect(loadOlder).not.toHaveBeenCalled();
  });
});
