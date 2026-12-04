import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { QuestionView } from '../models/question.models';
import { ApiClientService } from './api-client.service';
import {
  NotificationService,
  QUESTIONS_BURST_TAG,
  QUESTION_BURST_WINDOW_MS,
  questionNotificationTag,
} from './notification.service';
import { FleetStore } from '../state/fleet.store';
import { DecisionsStore } from '../state/decisions.store';
import { DEADLINE_ESCALATION_MS } from '../state/questions-logic';
import { QuestionsStore } from '../state/questions.store';

interface FakeOscillator {
  type: OscillatorType;
  frequency: { setValueAtTime: ReturnType<typeof vi.fn> };
  connect: ReturnType<typeof vi.fn>;
  start: ReturnType<typeof vi.fn>;
  stop: ReturnType<typeof vi.fn>;
}

interface FakeNotificationInstance {
  title: string;
  options?: NotificationOptions;
  onclick: ((ev: Event) => unknown) | null;
  close: ReturnType<typeof vi.fn>;
}

const BASE_NOW = Date.parse('2026-12-02T12:00:00Z');

function makeQuestion(over: Partial<QuestionView> & { id: string }): QuestionView {
  return {
    sid: `q-${over.id}`,
    chat_id: 'c1',
    chat_sid: 'c-1',
    chat_title: 'Fix auth flow',
    machine_name: 'mac-mini',
    agent: 'claude',
    kind: 'question',
    source: 'ask_user',
    prompt: `Question ${over.id}?`,
    allow_text: true,
    status: 'open',
    blocked_since: new Date(BASE_NOW).toISOString(),
    ask_count: 1,
    created_at: new Date(BASE_NOW).toISOString(),
    updated_at: new Date(BASE_NOW).toISOString(),
    impact: 1,
    messages: [],
    options: [{ id: 'opt1', label: 'Proceed', recommended: true }],
    ...over,
  };
}

describe('NotificationService (Decisions two-tier alerts)', () => {
  let service: NotificationService;
  let fleet: FleetStore;
  let questions: QuestionsStore;
  let decisions: DecisionsStore;

  let oscillators: FakeOscillator[];
  let notifications: FakeNotificationInstance[];
  let origAudioContext: unknown;
  let origNotification: unknown;
  let focusSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(BASE_NOW);

    oscillators = [];
    notifications = [];

    origAudioContext = (window as unknown as { AudioContext?: unknown }).AudioContext;
    origNotification = (window as unknown as { Notification?: unknown }).Notification;

    class MockAudioContext {
      state = 'running';
      currentTime = 1.0;
      destination = {};
      resume = vi.fn(async () => undefined);
      createOscillator(): FakeOscillator {
        const osc: FakeOscillator = {
          type: 'sine',
          frequency: { setValueAtTime: vi.fn() },
          connect: vi.fn(),
          start: vi.fn(),
          stop: vi.fn(),
        };
        oscillators.push(osc);
        return osc;
      }
      createGain() {
        return {
          gain: {
            setValueAtTime: vi.fn(),
            exponentialRampToValueAtTime: vi.fn(),
          },
          connect: vi.fn(),
        };
      }
    }

    class MockNotification {
      static permission: NotificationPermission = 'granted';
      static requestPermission = vi.fn(async () => 'granted' as NotificationPermission);
      onclick: ((ev: Event) => unknown) | null = null;
      close = vi.fn();
      constructor(
        public title: string,
        public options?: NotificationOptions,
      ) {
        notifications.push(this);
      }
    }

    (window as unknown as { AudioContext: unknown }).AudioContext = MockAudioContext;
    (window as unknown as { Notification: unknown }).Notification = MockNotification;
    focusSpy = vi.spyOn(window, 'focus').mockImplementation(() => undefined);

    const apiStub = {
      listQuestions: vi.fn(async () => ({ questions: [] })),
      holdQuestion: vi.fn(async (id: string) => {
        const cur = questions.question(id)!;
        return {
          ...cur,
          delegation: {
            ...cur.delegation!,
            held_at: new Date(BASE_NOW).toISOString(),
            held_remaining_ms: 10_000,
          },
        };
      }),
      resumeQuestion: vi.fn(async (id: string) => {
        const cur = questions.question(id)!;
        const { held_at: _h, held_remaining_ms: _r, ...rest } = cur.delegation!;
        return { ...cur, delegation: rest };
      }),
    };

    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        { provide: ApiClientService, useValue: apiStub },
      ],
    });

    fleet = TestBed.inject(FleetStore);
    questions = TestBed.inject(QuestionsStore);
    decisions = TestBed.inject(DecisionsStore);
    service = TestBed.inject(NotificationService);
  });

  afterEach(() => {
    TestBed.resetTestingModule();
    vi.useRealTimers();
    focusSpy.mockRestore();
    (window as unknown as { AudioContext?: unknown }).AudioContext = origAudioContext;
    (window as unknown as { Notification?: unknown }).Notification = origNotification;
  });

  it('defaults notify_desktop to true in FleetStore while staying toggleable', () => {
    expect(fleet.settings().notify_desktop).toBe(true);
    expect(fleet.settings().notify_sound).toBe(true);

    fleet.settings.update((s) => ({ ...s, notify_desktop: false }));
    const q = makeQuestion({ id: 'q-muted-desktop' });
    service.notifyQuestionArrival(q);
    vi.advanceTimersByTime(QUESTION_BURST_WINDOW_MS);

    expect(oscillators.length).toBe(2); // chime still plays
    expect(notifications.length).toBe(0); // desktop notification suppressed
  });

  it('plays gentle 2-note arrival chime and shows clickable OS notification for ask_user, prose, and Level 0 elicitations', () => {
    const openSpy = vi.spyOn(decisions, 'open');

    const elicitation = makeQuestion({
      id: 'q-elicit-0',
      source: 'elicitation',
      kind: 'permission',
      impact: 0,
      prompt: 'Allow running git status?',
    });
    questions.apply(elicitation);
    service.notifyQuestionArrival(elicitation);
    vi.advanceTimersByTime(QUESTION_BURST_WINDOW_MS);

    // Tier 1 gentle arrival chime: 2 sine notes
    expect(oscillators.length).toBe(2);
    expect(oscillators.every((o) => o.type === 'sine')).toBe(true);

    // OS desktop notification with per-question tag
    expect(notifications.length).toBe(1);
    expect(notifications[0].title).toContain('claude');
    expect(notifications[0].options?.body).toContain('Allow running git status?');
    expect(notifications[0].options?.tag).toBe(questionNotificationTag('q-elicit-0'));

    // Clicking focuses window, opens that question, and closes the notification
    notifications[0].onclick?.(new Event('click'));
    expect(focusSpy).toHaveBeenCalledTimes(1);
    expect(openSpy).toHaveBeenCalledWith('q:q-elicit-0');
    expect(notifications[0].close).toHaveBeenCalledTimes(1);

    // Also works for prose questions
    oscillators.length = 0;
    notifications.length = 0;
    const prose = makeQuestion({ id: 'q-prose', source: 'prose', prompt: 'Should I proceed with refactor?' });
    service.notifyQuestionArrival(prose);
    vi.advanceTimersByTime(QUESTION_BURST_WINDOW_MS);

    expect(oscillators.length).toBe(2);
    expect(notifications.length).toBe(1);
    expect(notifications[0].options?.tag).toBe(questionNotificationTag('q-prose'));
  });

  it('coalesces multiple question arrivals within the burst window into one chime and one summary notification', () => {
    const openSpy = vi.spyOn(decisions, 'open');

    service.notifyQuestionArrival(makeQuestion({ id: 'b1', prompt: 'First question?' }));
    vi.advanceTimersByTime(800);
    service.notifyQuestionArrival(makeQuestion({ id: 'b2', prompt: 'Second question?' }));
    vi.advanceTimersByTime(800);
    service.notifyQuestionArrival(makeQuestion({ id: 'b3', prompt: 'Third question?' }));

    // Nothing fired yet before window closes
    expect(oscillators.length).toBe(0);
    expect(notifications.length).toBe(0);

    vi.advanceTimersByTime(QUESTION_BURST_WINDOW_MS);

    // Single gentle chime (2 tones) and single summary notification
    expect(oscillators.length).toBe(2);
    expect(notifications.length).toBe(1);
    expect(notifications[0].title).toBe('3 questions need you');
    expect(notifications[0].options?.tag).toBe(QUESTIONS_BURST_TAG);

    notifications[0].onclick?.(new Event('click'));
    expect(focusSpy).toHaveBeenCalled();
    expect(openSpy).toHaveBeenCalledWith();
  });

  it('fires Tier 2 urgent 3-note chime and replacement-tag OS notification when a deliver_at grace deadline enters final ~15s', () => {
    const q = makeQuestion({
      id: 'q-grace',
      status: 'delegated',
      delegation: {
        state: 'decided',
        requested_at: new Date(BASE_NOW - 45_000).toISOString(),
        requested_by: { actor: 'user' },
        decided_at: new Date(BASE_NOW - 45_000).toISOString(),
        deliver_at: new Date(BASE_NOW + DEADLINE_ESCALATION_MS - 3_000).toISOString(),
        label: 'Proceed',
      },
    });
    questions.apply(q);

    service.checkEscalations(BASE_NOW);

    // Tier 2 urgent chime: 3 rising triangle notes
    expect(oscillators.length).toBe(3);
    expect(oscillators.every((o) => o.type === 'triangle')).toBe(true);
    const freqs = oscillators.map((o) => o.frequency.setValueAtTime.mock.calls[0][0] as number);
    expect(freqs[0]).toBeLessThan(freqs[1]);
    expect(freqs[1]).toBeLessThan(freqs[2]);

    // Re-sent with the same per-question replacement tag
    expect(notifications.length).toBe(1);
    expect(notifications[0].options?.tag).toBe(questionNotificationTag('q-grace'));
    expect(notifications[0].title).toContain('Deadline near');

    // Subsequent ticks do not spam duplicate escalations for the same reason
    service.checkEscalations(BASE_NOW + 1_000);
    expect(oscillators.length).toBe(3);
    expect(notifications.length).toBe(1);
  });

  it('never escalates manual questions regardless of wait time (calm queue)', () => {
    const q = makeQuestion({
      id: 'q-manual-calm',
      blocked_since: new Date(BASE_NOW - 10 * 60_000).toISOString(),
    });
    questions.apply(q);

    service.checkEscalations(BASE_NOW);

    expect(oscillators.length).toBe(0);
    expect(notifications.length).toBe(0);
  });

  it('uses Auto-approving copy for imminent auto_permission deadline escalations', () => {
    const q = makeQuestion({
      id: 'q-autoperm',
      kind: 'permission',
      source: 'elicitation',
      status: 'delegated',
      prompt: 'Run npm test?',
      delegation: {
        state: 'decided',
        source: 'auto_permission',
        requested_at: new Date(BASE_NOW - 80_000).toISOString(),
        requested_by: { actor: 'system', source: 'auto_permission' },
        decided_at: new Date(BASE_NOW - 80_000).toISOString(),
        deliver_at: new Date(BASE_NOW + 10_000).toISOString(),
        label: 'Allow once',
      },
    });
    questions.apply(q);

    service.checkEscalations(BASE_NOW);

    expect(oscillators.length).toBe(3);
    expect(notifications.length).toBe(1);
    expect(notifications[0].title).toContain('Deadline near');
    expect(notifications[0].options?.body).toContain('Auto-approving “Allow once” soon');
  });

  it('suppresses deadline escalation while the user holds the grace timer', async () => {
    const q = makeQuestion({
      id: 'q-held',
      status: 'delegated',
      delegation: {
        state: 'decided',
        requested_at: new Date(BASE_NOW - 45_000).toISOString(),
        requested_by: { actor: 'user' },
        decided_at: new Date(BASE_NOW - 45_000).toISOString(),
        deliver_at: new Date(BASE_NOW + 10_000).toISOString(),
        label: 'Proceed',
      },
    });
    questions.apply(q);
    await questions.toggleGraceHold('q-held');

    service.checkEscalations(BASE_NOW);
    expect(oscillators.length).toBe(0);
    expect(notifications.length).toBe(0);
  });
});
