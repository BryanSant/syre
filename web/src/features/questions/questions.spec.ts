import {  describe, expect, it } from 'vitest';
import { QuestionView } from '../../core/models/question.models';
import { 
  formatSince,
  groupQuestions,
  moveIndex,
  queueKey,
  sentMessage,
  sortQuestions } from '../../core/state/questions-logic';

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

  it('groups by issue in queue order', () => {
    const sorted = [
      q({ id: 'a', group_key: 'issue:SYR-2Q0CH', group_label: 'SYR-2Q0CH Questions and steering' }),
      q({ id: 'b', group_key: 'chat:c2', chat_title: 'Fix e2e' }),
      q({ id: 'c', group_key: 'issue:SYR-2Q0CH' }),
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

