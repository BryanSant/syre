import {  describe, expect, it } from 'vitest';
import { QuestionView } from '../../core/models/question.models';
import {
  activeCountdownDeadlineMs,
  autopilotRuleLabel,
  autopilotStopNotice,
  graceCountdown,
  graceCountdownLabel,
  isLeftWithUser,
  sentMessage,
  sortQuestions,
} from '../../core/state/questions-logic';

const NOW = Date.parse('2026-11-23T12:00:00Z');

/** Known issues, so Syre issue IDs mentioned in question text group cards. */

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

  it('formats receipts', () => {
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

describe('questions logic (autopilot left it with the user)', () => {
  const iso = (deltaMs: number) => new Date(NOW + deltaMs).toISOString();
  const waiting = (over: Partial<NonNullable<QuestionView['delegation']>> = {}): QuestionView['delegation'] => ({
    state: 'waiting',
    requested_at: iso(-60_000),
    requested_by: { actor: 'system', source: 'autopilot' },
    stop: 'not_reversible',
    ...over,
  });

  it('a not-reversible wait counts down to its deadline, and not at all without one', () => {
    const timed = q({ id: 'timed', delegation: waiting({ deliver_at: iso(5 * 60_000) }) });
    const g = graceCountdown(timed, NOW);
    expect(g).toMatchObject({ remainingSeconds: 300, held: false, urgent: false });
    expect(g?.percent).toBeCloseTo((5 / 6) * 100, 3);
    expect(graceCountdownLabel(timed, g!)).toBe('Autopilot continues in 5m');
    expect(activeCountdownDeadlineMs(timed)).toBe(NOW + 5 * 60_000);
    expect(graceCountdown(timed, NOW + 5 * 60_000 - 10_000)).toMatchObject({ remainingSeconds: 10, urgent: true });

    const forever = q({ id: 'forever', delegation: waiting() });
    expect(graceCountdown(forever, NOW)).toBeNull();
    expect(activeCountdownDeadlineMs(forever)).toBeNull();
    expect(isLeftWithUser(forever)).toBe(true);
    expect(autopilotStopNotice(forever, null)).toBe('Not reversible: autopilot left this one with you.');
  });

  it('a held wait keeps its remainder and is nobody’s deadline', () => {
    const held = q({ id: 'held', delegation: waiting({ held_at: iso(-5_000), held_remaining_ms: 90_000 }) });
    const g = graceCountdown(held, NOW);
    expect(g).toMatchObject({ remainingSeconds: 90, held: true, urgent: false });
    expect(graceCountdownLabel(held, g!)).toBe('Timer held · 1m 30s left');
    expect(activeCountdownDeadlineMs(held)).toBeNull();
    expect(autopilotStopNotice(held, g)).toContain('Its timer is held with 1m 30s left');
  });

  it('the loop cap has a reason and never a countdown; a closed question has neither', () => {
    const capped = q({
      id: 'capped',
      delegation: waiting({ stop: 'loop_cap', note: 'Autopilot answered 5 in a row: checking in', deliver_at: iso(60_000) }),
    });
    expect(graceCountdown(capped, NOW)).toBeNull();
    expect(autopilotStopNotice(capped, null)).toBe('Autopilot answered 5 in a row: checking in');

    const answered = q({ id: 'done', status: 'answered', delegation: waiting({ deliver_at: iso(60_000) }) });
    expect(graceCountdown(answered, NOW)).toBeNull();
    expect(autopilotStopNotice(answered, null)).toBe('');
    expect(autopilotStopNotice(q({ id: 'plain' }), null)).toBe('');
  });

  it('a waiting question with a deadline sorts with the countdowns, soonest first', () => {
    const list = [
      q({ id: 'plain', impact: 'high' }),
      q({ id: 'wait-10m', impact: 'low', delegation: waiting({ deliver_at: iso(10 * 60_000) }) }),
      q({
        id: 'grace-1m',
        impact: 'low',
        status: 'delegated',
        delegation: { state: 'decided', requested_at: iso(-1000), requested_by: { actor: 'system' }, deliver_at: iso(60_000) },
      }),
      q({ id: 'wait-forever', impact: 'low', delegation: waiting() }),
    ];
    expect(sortQuestions(list, NOW).map((x) => x.id)).toEqual(['grace-1m', 'wait-10m', 'plain', 'wait-forever']);
  });

  it('every rule has its words', () => {
    expect(autopilotRuleLabel('recommendation')).toBe("the agent's recommendation");
    expect(autopilotRuleLabel('prose_confident_recommendation')).toBe("the agent's own recommendation, read from its message");
    expect(autopilotRuleLabel('orchestrator')).toBe('the orchestrator decided');
    expect(autopilotRuleLabel('not_reversible_timeout')).toBe('the not-reversible timeout ran out');
    expect(autopilotRuleLabel(undefined)).toBe('');
  });
});
