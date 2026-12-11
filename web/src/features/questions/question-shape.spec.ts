import { describe, expect, it } from 'vitest';
import type { QuestionView } from '../../core/models/question.models';
import {
  askContext,
  OBSERVED_ALLOW_OPTION,
  OBSERVED_DENY_OPTION,
  askKind,
  askKindLabel,
  askKindRowLabel,
  askLayout,
  askerName,
  inConfirmBatch,
  primaryLabel,
  recommendationText,
  spokenDuration,
} from './question-shape';

function q(over: Partial<QuestionView> = {}): QuestionView {
  const now = new Date().toISOString();
  return {
    id: 'q1',
    sid: 'q1',
    chat_id: 'c1',
    kind: 'question',
    source: 'prose',
    prompt: 'Push the branch?',
    allow_text: true,
    status: 'open',
    agent: 'claude',
    ask_count: 1,
    blocked_since: now,
    created_at: now,
    updated_at: now,
    messages: [],
    ...over,
  };
}

const goAhead = { id: 'go_ahead', label: 'Go ahead', consequence: ' I recommend pushing. ', recommended: true };
const no = { id: 'no', label: 'No' };

describe('question shape', () => {
  it('names the kind of ask', () => {
    expect(askKind(q({ prose_shape: 'confirm' }))).toBe('confirm');
    expect(askKind(q({ prose_shape: 'choice' }))).toBe('choice');
    expect(askKind(q({ prose_shape: 'open' }))).toBe('open');
    expect(askKind(q({ source: 'observed' }))).toBe('prompt');
    expect(askKind(q({ kind: 'permission', source: 'observed' }))).toBe('permission');
    // ask_user: a choice when it lists options, else words.
    expect(askKind(q({ source: 'ask_user', options: [no] }))).toBe('choice');
    expect(askKind(q({ source: 'ask_user' }))).toBe('open');
  });

  it('picks one primary and the option that says no', () => {
    const confirm = askLayout(q({ prose_shape: 'confirm', options: [no, goAhead] }));
    expect([confirm.primary?.id, confirm.negative?.id, confirm.others, confirm.list]).toEqual(['go_ahead', 'no', [], false]);

    const permission = askLayout(
      q({
        kind: 'permission',
        options: [
          { id: 'always', label: 'Always allow', kind: 'allow_always' },
          { id: 'deny', label: 'Deny', kind: 'reject_once' },
          { id: 'allow', label: 'Allow', kind: 'allow_once' },
        ],
      }),
    );
    expect([permission.primary?.id, permission.negative?.id, permission.others.map((o) => o.id)]).toEqual([
      'allow',
      'deny',
      ['always'],
    ]);

    const choice = askLayout(
      q({ prose_shape: 'choice', options: [{ id: 'option_1', label: 'A' }, { id: 'option_2', label: 'B', recommended: true }] }),
    );
    expect([choice.primary?.id, choice.others.map((o) => o.id), choice.list]).toEqual(['option_2', ['option_1', 'option_2'], true]);

    const open = askLayout(q({ prose_shape: 'open', options: [{ id: 'you_decide', label: 'You decide' }] }));
    expect([open.primary?.id, open.others, open.list]).toEqual(['you_decide', [], false]);
  });

  it('says when a click also adopts the session', () => {
    const managed = q({ prose_shape: 'confirm', options: [goAhead, no] });
    expect(primaryLabel(managed, askLayout(managed))).toBe('Go ahead');
    const observed = q({ prose_shape: 'confirm', options: [goAhead, no], observed: true, adopt_eligible: true });
    expect(primaryLabel(observed, askLayout(observed))).toBe('Adopt and go ahead');
    const prompt = q({
      kind: 'permission',
      source: 'observed',
      observed: true,
      adopt_eligible: true,
      options: [{ id: 'allow', label: 'Allow', kind: 'allow_once' }],
    });
    expect(primaryLabel(prompt, askLayout(prompt))).toBe('Adopt and allow');
    expect(askerName(observed)).toBe('Claude in a terminal');
    expect(askerName(q({ orchestrator: true }))).toBe('Orchestrator');
  });

  it("quotes a confirm's recommendation and collapses the end of a prose message", () => {
    const confirm = q({ prose_shape: 'confirm', options: [goAhead, no], context: 'One.\n\nTwo.\n\nThree.' });
    expect(recommendationText(confirm, askLayout(confirm))).toBe('I recommend pushing.');
    expect(askContext(confirm, 'confirm')).toEqual({ label: 'the end of its message (3 paragraphs)', open: false });
    expect(askContext(q({ context: 'One.' }), 'open')).toEqual({ label: 'the end of its message', open: true });
    expect(askContext(q({ source: 'ask_user', why_now: 'Blocks the release' }), 'choice')).toEqual({
      label: 'Context and why now',
      open: true,
    });
    expect(askContext(q(), 'open')).toBeNull();
    const choice = q({ prose_shape: 'choice', options: [goAhead] });
    expect(recommendationText(choice, askLayout(choice))).toBe('');
  });

  it('speaks a waiting time', () => {
    expect(spokenDuration(30_000)).toBe('30 seconds');
    expect(spokenDuration(60_000)).toBe('1 minute');
    expect(spokenDuration(65 * 60_000)).toBe('1 hour 5 minutes');
    expect(spokenDuration(48 * 3_600_000)).toBe('2 days');
  });

  it('batches only open, direct confirms that have Go ahead', () => {
    const confirm = q({ prose_shape: 'confirm', options: [goAhead, no] });
    expect(inConfirmBatch(confirm)).toBe(true);
    expect(inConfirmBatch({ ...confirm, observed: true, adopt_eligible: true })).toBe(false);
    expect(inConfirmBatch({ ...confirm, status: 'delegated' })).toBe(false);
    expect(inConfirmBatch({ ...confirm, snoozed_until: new Date(Date.now() + 60_000).toISOString() })).toBe(false);
    expect(inConfirmBatch({ ...confirm, options: [{ id: 'option_1', label: 'Yes' }, no] })).toBe(false);
    expect(inConfirmBatch(q({ prose_shape: 'choice', options: [goAhead] }))).toBe(false);
    expect(inConfirmBatch(q({ prose_shape: 'multi', options: [goAhead, no] }))).toBe(false);
  });

  it('a multi lists every option as a checkbox, with no primary and no option that says no', () => {
    const options = [
      { id: 'option_1', label: 'Fix the flaky test', recommended: true },
      { id: 'option_2', label: 'Bump the lockfile' },
      { id: 'option_3', label: 'Update the changelog' },
    ];
    const multi = q({ prose_shape: 'multi', options });
    expect(askKind(multi)).toBe('multi');
    expect(askKindLabel('multi')).toBe('Pick any');
    expect(askKindRowLabel('multi')).toBe('pick any');
    expect(askKindRowLabel('confirm')).toBe('confirm');
    expect(askLayout(multi)).toEqual({ kind: 'multi', others: options, list: false, checks: true });
    expect(askLayout(q({ prose_shape: 'choice', options })).checks).toBe(false);
    // An observed session's multi keeps its shape.
    expect(askKind(q({ prose_shape: 'multi', options, observed: true, adopt_eligible: true }))).toBe('multi');
    expect(recommendationText(multi, askLayout(multi))).toBe('');
  });

  it("lays out an observed session's permission prompt as a permission and never batches it", () => {
    const prompt = q({
      kind: 'permission',
      source: 'observed',
      chat_id: '',
      observed: true,
      adopt_eligible: true,
      permission: { action: 'run', tool: 'Bash', command: 'rm -rf dist' },
      options: [
        { id: OBSERVED_ALLOW_OPTION, label: 'Allow', kind: 'allow_once' },
        { id: OBSERVED_DENY_OPTION, label: 'Deny', kind: 'reject_once' },
      ],
    });
    const layout = askLayout(prompt);
    expect(layout.kind).toBe('permission');
    expect(layout.primary?.id).toBe(OBSERVED_ALLOW_OPTION);
    expect(layout.negative?.id).toBe(OBSERVED_DENY_OPTION);
    expect(layout.others).toEqual([]);
    expect(primaryLabel(prompt, layout)).toBe('Adopt and allow');
    expect(inConfirmBatch(prompt)).toBe(false);
    // Without a known call it is the free-text prompt it was.
    expect(askKind(q({ source: 'observed', observed: true, adopt_eligible: true }))).toBe('prompt');
  });
});
