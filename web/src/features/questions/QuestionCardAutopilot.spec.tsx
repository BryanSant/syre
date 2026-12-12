import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import type { QuestionDelegation, QuestionView } from '../../core/models/question.models';
import { QuestionCard } from './QuestionCard';

const iso = (deltaMs: number) => new Date(Date.now() + deltaMs).toISOString();

const confirmOptions = [
  { id: 'go_ahead', label: 'Go ahead', consequence: 'I recommend pushing the tag after CI.', recommended: true },
  { id: 'no', label: 'No', consequence: 'Tells the agent not to, and to wait for your next instruction.' },
];

function question(overrides: Partial<QuestionView> = {}): QuestionView {
  return {
    id: 'q-auto-1',
    sid: 'qauto1',
    chat_id: 'chat-1',
    chat_sid: 'c1',
    worker_id: 'w1',
    machine_name: 'bocabox',
    agent: 'claude',
    kind: 'question',
    source: 'prose',
    prose_rule: 'question_mark',
    prose_shape: 'confirm',
    prose_stakes: 'elevated',
    prompt: 'Should I push the 0.72.0 tag now?',
    options: confirmOptions,
    recommendation: 'go_ahead',
    allow_text: true,
    status: 'open',
    ask_count: 1,
    blocked_since: iso(-60_000),
    created_at: iso(-60_000),
    updated_at: iso(-60_000),
    messages: [],
    ...overrides,
  };
}

function waiting(over: Partial<QuestionDelegation> = {}): QuestionDelegation {
  return {
    state: 'waiting',
    requested_at: iso(-60_000),
    requested_by: { actor: 'system', source: 'autopilot' },
    auto: true,
    autonomy_level: 'full_autopilot',
    stop: 'not_reversible',
    note: 'Not reversible: waiting for you',
    ...over,
  };
}

function mount(q: QuestionView, layout: 'detail' | 'inline' = 'detail') {
  const app = createAppContainer({ hostWindow: null });
  app.questions.apply(q);
  flush();
  const hold = vi
    .spyOn(app.api, 'holdQuestion')
    .mockImplementation(() =>
      Promise.resolve({ ...q, delegation: { ...q.delegation!, deliver_at: undefined, held_at: iso(0), held_remaining_ms: 240_000 } }),
    );
  const resume = vi
    .spyOn(app.api, 'resumeQuestion')
    .mockImplementation(() => Promise.resolve({ ...q, delegation: { ...q.delegation!, deliver_at: iso(240_000) } }));
  const view = render(() => (
    <AppContext value={app}>
      <QuestionCard question={app.questions.question(q.id) ?? q} layout={layout} />
    </AppContext>
  ));
  return {
    app,
    hold,
    resume,
    done: () => {
      view.unmount();
      app.dispose();
    },
  };
}

describe('QuestionCard (autopilot left it with the user)', () => {
  it('not reversible with no timeout: says why, with no countdown and no Hold', () => {
    const t = mount(question({ delegation: waiting() }));

    const notice = screen.getByTestId('question-autopilot-stop');
    expect(notice).toHaveAttribute('data-stop', 'not_reversible');
    expect(notice).toHaveTextContent('Not reversible: autopilot left this one with you.');
    expect(screen.queryByTestId('question-grace-countdown')).not.toBeInTheDocument();
    expect(screen.queryByTestId('question-hold')).not.toBeInTheDocument();
    // It is the user's to answer, like any open question.
    expect(screen.queryByTestId('question-proposal-card')).not.toBeInTheDocument();
    expect(screen.getByTestId('question-option-go_ahead')).toBeEnabled();

    t.done();
  });

  it('not reversible with a timeout: counts down to when autopilot continues, and Hold stops it', async () => {
    const t = mount(question({ delegation: waiting({ deliver_at: iso(4 * 60_000 + 30_000) }) }));

    const notice = screen.getByTestId('question-autopilot-stop');
    expect(notice).toHaveTextContent(/If you do not answer in 4m( 30s| 29s)?, autopilot handles it as a routine question\./);
    expect(screen.getByTestId('question-grace-label')).toHaveTextContent(/^Autopilot continues in 4m/);
    const bar = screen.getByTestId('question-grace-bar');
    expect(bar).toHaveAttribute('aria-label', 'Time remaining before autopilot continues');
    expect(Number(bar.getAttribute('aria-valuenow'))).toBeGreaterThan(70);
    const holdBtn = screen.getByTestId('question-hold');
    expect(holdBtn).toHaveTextContent('Hold');
    expect(holdBtn).toHaveAttribute('aria-pressed', 'false');

    await fireEvent.click(holdBtn);
    await waitFor(() => expect(t.hold).toHaveBeenCalledWith('q-auto-1'));
    await waitFor(() => expect(screen.getByTestId('question-hold')).toHaveTextContent('Resume'));
    expect(screen.getByTestId('question-grace-label')).toHaveTextContent('Timer held · 4m left');
    expect(screen.getByTestId('question-autopilot-stop')).toHaveTextContent(
      'Its timer is held with 4m left; Resume lets autopilot continue.',
    );

    await fireEvent.click(screen.getByTestId('question-hold'));
    await waitFor(() => expect(t.resume).toHaveBeenCalledWith('q-auto-1'));
    await waitFor(() => expect(screen.getByTestId('question-hold')).toHaveTextContent('Hold'));

    t.done();
  });

  it('the countdown and Hold are on the card in a chat too (the phone shows the same card)', () => {
    const t = mount(question({ delegation: waiting({ deliver_at: iso(50 * 60_000) }) }), 'inline');

    expect(screen.getByTestId('question-autopilot-stop')).toBeInTheDocument();
    expect(screen.getByTestId('question-grace-label')).toHaveTextContent(/^Autopilot continues in (50m|49m)/);
    expect(screen.getByTestId('question-hold')).toBeInTheDocument();

    t.done();
  });

  it('the loop cap: shows the hub’s reason, with no countdown', () => {
    const t = mount(
      question({
        prose_stakes: 'routine',
        delegation: waiting({ stop: 'loop_cap', note: 'Autopilot answered 5 in a row: checking in' }),
      }),
    );

    const notice = screen.getByTestId('question-autopilot-stop');
    expect(notice).toHaveAttribute('data-stop', 'loop_cap');
    expect(notice).toHaveTextContent('Autopilot answered 5 in a row: checking in');
    expect(screen.queryByTestId('question-grace-countdown')).not.toBeInTheDocument();
    expect(screen.queryByTestId('question-hold')).not.toBeInTheDocument();
    expect(screen.getByTestId('question-option-go_ahead')).toBeEnabled();

    t.done();
  });

  it('a question autopilot has not stopped on shows no such notice', () => {
    const t = mount(question({ prose_stakes: 'routine' }));
    expect(screen.queryByTestId('question-autopilot-stop')).not.toBeInTheDocument();
    t.done();
  });
});

describe('QuestionCard (automatic answers)', () => {
  it('auto-override: the recommendation counts down with Hold before it is sent', () => {
    const t = mount(
      question({
        prose_stakes: 'routine',
        status: 'delegated',
        delegation: {
          state: 'decided',
          requested_at: iso(-10_000),
          requested_by: { actor: 'system', source: 'autopilot' },
          auto: true,
          source: 'recommendation',
          autonomy_level: 'auto_override',
          rule: 'prose_confident_recommendation',
          option_id: 'go_ahead',
          label: 'Go ahead',
          decided_at: iso(-10_000),
          deliver_at: iso(9 * 60_000 + 50_000),
        },
      }),
    );

    expect(screen.getByTestId('question-proposal-heading')).toHaveTextContent("Autopilot's proposed answer");
    expect(screen.getByTestId('question-proposal-choice')).toHaveTextContent('Go ahead');
    expect(screen.getByTestId('question-grace-label')).toHaveTextContent(/^Auto-answering in 9m/);
    expect(screen.getByTestId('question-hold')).toHaveTextContent('Hold');
    expect(screen.queryByTestId('question-autopilot-stop')).not.toBeInTheDocument();

    t.done();
  });

  const answered = (rule: QuestionDelegation['rule'], actor: string): QuestionView =>
    question({
      status: 'answered',
      answer: { option_id: 'go_ahead', label: 'Go ahead', by: { actor, source: 'autopilot' }, at: iso(-1000), delivered_at: iso(-1000) },
      delegation: {
        state: 'delivered',
        requested_at: iso(-2000),
        requested_by: { actor: 'system', source: 'autopilot' },
        auto: true,
        source: rule === 'orchestrator' ? 'orchestrator' : 'recommendation',
        autonomy_level: 'full_autopilot',
        rule,
        option_id: 'go_ahead',
        label: 'Go ahead',
      },
    });

  it.each([
    ['prose_confident_recommendation', 'system', "Autopilot · the agent's own recommendation, read from its message"],
    ['recommendation', 'system', "Autopilot · the agent's recommendation"],
    ['orchestrator', 'orchestrator', 'Autopilot · the orchestrator decided'],
    ['not_reversible_timeout', 'system', 'Autopilot · the not-reversible timeout ran out'],
  ] as const)('the receipt of an answer by %s names the rule', (rule, actor, text) => {
    const t = mount(answered(rule, actor));

    expect(screen.getByTestId('question-receipt')).toHaveTextContent('Go ahead');
    const named = screen.getByTestId('question-receipt-rule');
    expect(named).toHaveAttribute('data-rule', rule);
    expect(named).toHaveTextContent(text);

    t.done();
  });

  it('the receipt of the user’s own answer names no rule', () => {
    const t = mount(
      question({
        status: 'answered',
        answer: { option_id: 'no', label: 'No', by: { actor: 'user' }, at: iso(-1000), delivered_at: iso(-1000) },
      }),
    );

    expect(screen.getByTestId('question-receipt')).toBeInTheDocument();
    expect(screen.queryByTestId('question-receipt-rule')).not.toBeInTheDocument();

    t.done();
  });
});
