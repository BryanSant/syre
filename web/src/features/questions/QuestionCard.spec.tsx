import { fireEvent, render, screen, waitFor, within } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import type { QuestionView } from '../../core/models/question.models';
import { QuestionCard } from './QuestionCard';

function observedQuestion(overrides: Partial<QuestionView> = {}): QuestionView {
  const now = new Date().toISOString();
  return {
    id: 'q-obs-1',
    sid: 'qobs01',
    chat_id: '',
    task_id: 'task-ext-1',
    task_sid: 'tc89nv',
    task_title: 'Maven Central 429 Google fallback',
    worker_id: 'w1',
    machine_name: 'bocabox',
    agent: 'claude',
    kind: 'question',
    source: 'prose',
    prompt: 'Should I push the 0.72.0 tag now?',
    context: 'The 0.72.0 notes are drafted on branch tk-notes-0720.',
    allow_text: true,
    status: 'open',
    observed: true,
    adopt_eligible: true,
    ask_count: 1,
    blocked_since: now,
    created_at: now,
    updated_at: now,
    messages: [],
    ...overrides,
  };
}

function managed(overrides: Partial<QuestionView> = {}): QuestionView {
  return observedQuestion({
    id: 'q-prose-1',
    sid: 'qpr001',
    chat_id: 'chat-1',
    chat_sid: 'c1',
    observed: false,
    adopt_eligible: false,
    prose_rule: 'question_mark',
    ...overrides,
  });
}

/** An observed session stopped at its own permission prompt, with the call it asks about. */
function observedPermission(overrides: Partial<QuestionView> = {}): QuestionView {
  return observedQuestion({
    id: 'q-obs-perm-1',
    sid: 'qobsp1',
    kind: 'permission',
    source: 'observed',
    category: 'observed',
    prompt: 'npm publish --tag next',
    context: undefined,
    permission: { action: 'run', tool: 'Bash', command: 'npm publish --tag next', summary: 'Publish the next tag' },
    options: [
      { id: 'observed_allow', label: 'Allow', kind: 'allow_once' },
      { id: 'observed_deny', label: 'Deny', kind: 'reject_once' },
    ],
    ...overrides,
  });
}

const confirmOptions = [
  { id: 'go_ahead', label: 'Go ahead', consequence: 'I recommend pushing the tag after CI.', recommended: true },
  { id: 'no', label: 'No', consequence: 'Tells the agent not to, and to wait for your next instruction.' },
];
const choiceOptions = [
  { id: 'option_1', label: 'Redis, shared across hub replicas', recommended: true },
  { id: 'option_2', label: 'In-process token bucket' },
  { id: 'option_3', label: 'SQLite table with a sweep' },
];
const multiOptions = [
  { id: 'option_1', label: 'Fix the flaky test' },
  { id: 'option_2', label: 'Bump the lockfile', recommended: true },
  { id: 'option_3', label: 'Update the changelog' },
];
const youDecide = [
  { id: 'you_decide', label: 'You decide', consequence: 'Tells the agent to use its own judgement and continue.' },
];

function mount(q: QuestionView, props: { layout?: 'detail' | 'inline'; shortcuts?: boolean } = {}) {
  const app = createAppContainer({ hostWindow: null });
  app.questions.apply(q);
  flush();
  const answer = vi.spyOn(app.api, 'answerQuestion').mockResolvedValue({ ...q, status: 'answered' });
  const view = render(() => (
    <AppContext value={app}>
      <QuestionCard question={app.questions.question(q.id) ?? q} layout={props.layout} shortcuts={props.shortcuts} />
    </AppContext>
  ));
  return {
    app,
    answer,
    done: () => {
      view.unmount();
      app.dispose();
    },
  };
}

describe('QuestionCard (observed external sessions)', () => {
  it('says that answering adopts the session, and sends the typed reply through adopt-reply', () => {
    const t = mount(observedQuestion());

    expect(screen.getByTestId('question-asker')).toHaveTextContent('Claude in a terminal');
    expect(screen.getByTestId('question-title')).toHaveTextContent('Should I push the 0.72.0 tag now?');
    expect(screen.getByTestId('question-adopt-note')).toHaveTextContent(
      'Answering here closes this CLI session in your terminal and continues it in Syre.',
    );
    expect(screen.getByTestId('question-reply-input')).toBeInTheDocument();
    expect(screen.getByTestId('question-reply-send')).toHaveTextContent('Adopt and reply');
    expect(screen.getByTestId('question-dismiss')).toHaveTextContent('Not waiting on me');
    // A read-only side chat works on observed sessions without adopting; orchestrator delegation still needs adoption.
    expect(screen.getByTestId('question-discuss')).not.toBeDisabled();
    expect(screen.queryByTestId('question-delegate')).not.toBeInTheDocument();

    t.done();
  });

  it('handles 409 busy conflict on adopt-reply and retries with force_stop=true', async () => {
    const q = observedQuestion();
    const t = mount(q);
    const adoptSpy = vi
      .spyOn(t.app.api, 'adoptReplyQuestion')
      .mockResolvedValueOnce({
        adopt: {
          ok: false,
          state: 'conflict',
          task_id: 'task-ext-1',
          live: true,
          pid: 4242,
          status: 'idle',
          active_jobs: 2,
          can_stop: true,
          reason: 'This session is currently active (PID 4242).',
        },
        error: 'This session is currently active (PID 4242).',
      })
      .mockResolvedValueOnce({
        adopt: {
          ok: true,
          state: 'adopted',
          task_id: 'task-ext-1',
          chat_id: 'chat-new-1',
          chat_sid: 'cnew01',
          stopped_pid: 4242,
        },
        question: {
          ...q,
          chat_id: 'chat-new-1',
          chat_sid: 'cnew01',
          observed: false,
          status: 'answered',
          answer: {
            text: 'Go ahead',
            by: { actor: 'user', source: 'web', confidence: 'certain' },
            at: new Date().toISOString(),
          },
        },
      });

    await fireEvent.input(screen.getByTestId('question-reply-input'), { target: { value: 'Go ahead' } });
    await fireEvent.click(screen.getByTestId('question-reply-send'));

    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(1, q.id, { text: 'Go ahead', force_stop: undefined });
      expect(screen.getByTestId('question-adopt-conflict')).toHaveTextContent('PID 4242');
      expect(screen.getByTestId('question-adopt-conflict')).toHaveTextContent('2 active background jobs');
    });

    await fireEvent.click(screen.getByTestId('question-adopt-force'));

    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(2, q.id, { text: 'Go ahead', force_stop: true });
      expect(t.app.questions.question(q.id)?.status).toBe('answered');
    });

    t.done();
  });

  it('reports an adopt-reply the hub refused without a live conflict, and offers no Stop CLI', async () => {
    const t = mount(observedQuestion());
    // A 409 with only an error: the question closed meanwhile, or its machine is offline.
    const adoptSpy = vi
      .spyOn(t.app.api, 'adoptReplyQuestion')
      .mockResolvedValueOnce({ error: 'bocabox is not connected' });

    const input = screen.getByTestId('question-reply-input') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'Go ahead' } });
    await fireEvent.click(screen.getByTestId('question-reply-send'));

    await waitFor(() => {
      expect(adoptSpy).toHaveBeenCalledTimes(1);
      expect(t.app.questions.error()).toBe('bocabox is not connected');
    });
    expect(screen.queryByTestId('question-adopt-conflict')).not.toBeInTheDocument();
    expect(input.value).toBe('Go ahead');
    expect(screen.getByTestId('question-reply-send')).not.toBeDisabled();

    t.done();
  });

  it('shows a read-only note and Not waiting on me for a prompt that cannot be adopted', () => {
    const t = mount(
      observedQuestion({
        id: 'q-obs-2',
        source: 'observed',
        prompt: 'approve Bash',
        adopt_eligible: false,
        observed_client: 'vscode-agent-host',
      }),
    );

    expect(screen.getByTestId('question-kind')).toHaveTextContent('Prompt');
    expect(screen.getByTestId('question-asker')).toHaveTextContent('Claude in VS Code');
    expect(screen.getByTestId('question-observed-readonly')).toHaveTextContent('Started in VS Code');
    expect(screen.queryByTestId('question-reply-input')).not.toBeInTheDocument();
    expect(screen.getByTestId('question-dismiss')).toHaveTextContent('Not waiting on me');

    t.done();
  });

  it("makes an observed confirm's primary Adopt and go ahead, sent through adopt-reply, again with force_stop after a conflict", async () => {
    const q = observedQuestion({ prose_rule: 'question_mark', prose_shape: 'confirm', options: confirmOptions });
    const t = mount(q);
    const adoptSpy = vi
      .spyOn(t.app.api, 'adoptReplyQuestion')
      .mockResolvedValueOnce({
        adopt: { ok: false, state: 'conflict', task_id: 'task-ext-1', live: true, pid: 4242, status: 'idle', can_stop: true },
        error: 'This session is currently active (PID 4242).',
      })
      .mockResolvedValueOnce({
        adopt: { ok: true, state: 'adopted', task_id: 'task-ext-1', chat_id: 'chat-new-1', chat_sid: 'cnew01' },
        question: { ...q, chat_id: 'chat-new-1', observed: false, status: 'answered' },
      });

    const primary = screen.getByTestId('question-option-go_ahead');
    expect(primary).toHaveTextContent('Adopt and go ahead');
    expect(primary).toHaveAttribute('data-primary');
    expect(screen.getByTestId('question-option-no')).toHaveTextContent('No');
    await fireEvent.click(primary);
    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(1, q.id, { option_id: 'go_ahead', text: undefined, force_stop: undefined });
      expect(screen.getByTestId('question-adopt-conflict')).toBeInTheDocument();
    });
    expect(t.answer).not.toHaveBeenCalled();
    expect(screen.getByTestId('question-adopt-force')).not.toBeDisabled();
    await fireEvent.click(screen.getByTestId('question-adopt-force'));
    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(2, q.id, { option_id: 'go_ahead', text: undefined, force_stop: true });
      expect(t.app.questions.question(q.id)?.status).toBe('answered');
    });

    t.done();
  });

  it("shows an observed permission prompt's call, Adopt and allow, Deny, and that answering closes the CLI", () => {
    const t = mount(observedPermission());

    expect(screen.getByTestId('question-card')).toHaveAttribute('data-kind', 'permission');
    expect(screen.getByTestId('question-title')).toHaveTextContent('npm publish --tag next');
    const detail = screen.getByTestId('permission-detail');
    expect(detail).toHaveTextContent('npm publish --tag next');
    expect(detail).toHaveTextContent('Publish the next tag');
    const note = screen.getByTestId('question-adopt-note');
    expect(note).toHaveTextContent('Answering here closes this CLI session in your terminal and continues it in Syre.');
    expect(note).toHaveTextContent('Allow lets the agent run this one action there');
    expect(note).toHaveAttribute('data-tone', 'amber');

    const allow = screen.getByTestId('question-option-observed_allow');
    expect(allow).toHaveTextContent('Adopt and allow');
    expect(allow).toHaveAttribute('data-primary');
    expect(screen.getByTestId('question-option-observed_deny')).toHaveTextContent('Deny');
    expect(screen.getByTestId('question-action-row').querySelectorAll('[data-option]')).toHaveLength(2);
    // A read-only side chat works on observed sessions without adopting; orchestrator delegation still needs adoption.
    expect(screen.getByTestId('question-discuss')).not.toBeDisabled();
    expect(screen.queryByTestId('question-delegate')).not.toBeInTheDocument();
    expect(screen.getByTestId('question-dismiss')).toHaveTextContent('Not waiting on me');

    t.done();
  });

  it('names the app an observed permission prompt runs in', () => {
    const t = mount(observedPermission({ observed_client: 'vscode-agent-host' }));
    expect(screen.getByTestId('question-adopt-note')).toHaveTextContent(
      'Answering here closes this CLI session in VS Code and continues it in Syre.',
    );
    t.done();
  });

  it('sends Adopt and allow through adopt-reply, and again with force_stop after the live conflict', async () => {
    const q = observedPermission();
    const t = mount(q);
    const adoptSpy = vi
      .spyOn(t.app.api, 'adoptReplyQuestion')
      .mockResolvedValueOnce({
        adopt: { ok: false, state: 'conflict', task_id: 'task-ext-1', live: true, pid: 4242, status: 'awaiting_decision', can_stop: true },
        error: 'This session is currently active (PID 4242).',
      })
      .mockResolvedValueOnce({
        adopt: { ok: true, state: 'adopted', task_id: 'task-ext-1', chat_id: 'chat-new-1', chat_sid: 'cnew01' },
        question: { ...q, chat_id: 'chat-new-1', observed: false, status: 'answered' },
      });
    const toast = vi.spyOn(t.app.toast, 'showInfo');

    await fireEvent.click(screen.getByTestId('question-option-observed_allow'));
    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(1, q.id, { option_id: 'observed_allow', text: undefined, force_stop: undefined });
      expect(screen.getByTestId('question-adopt-conflict')).toHaveTextContent('PID 4242');
    });
    expect(t.answer).not.toHaveBeenCalled();
    await fireEvent.click(screen.getByTestId('question-adopt-force'));
    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(2, q.id, { option_id: 'observed_allow', text: undefined, force_stop: true });
      expect(t.app.questions.question(q.id)?.status).toBe('answered');
    });
    expect(toast).toHaveBeenCalledWith(expect.stringContaining('allowed the action'));

    t.done();
  });

  it('sends Deny through adopt-reply with the typed note', async () => {
    const q = observedPermission();
    const t = mount(q);
    const adoptSpy = vi.spyOn(t.app.api, 'adoptReplyQuestion').mockResolvedValue({
      adopt: { ok: true, state: 'adopted', task_id: 'task-ext-1', chat_id: 'chat-new-1', chat_sid: 'cnew01' },
      question: { ...q, chat_id: 'chat-new-1', observed: false, status: 'answered' },
    });

    await fireEvent.input(screen.getByTestId('question-reply-input'), { target: { value: 'Publish with --dry-run first.' } });
    await fireEvent.click(screen.getByTestId('question-option-observed_deny'));
    await waitFor(() =>
      expect(adoptSpy).toHaveBeenCalledWith(q.id, {
        option_id: 'observed_deny',
        text: 'Publish with --dry-run first.',
        force_stop: undefined,
      }),
    );
    expect(t.answer).not.toHaveBeenCalled();

    t.done();
  });

  it('leaves Adopt and allow and Deny disabled where the session cannot be adopted', () => {
    const t = mount(observedPermission({ adopt_eligible: false }));
    expect(screen.getByTestId('question-option-observed_allow')).toBeDisabled();
    expect(screen.getByTestId('question-option-observed_deny')).toBeDisabled();
    expect(screen.getByTestId('question-observed-readonly')).toBeInTheDocument();
    t.done();
  });

  it('leaves the options of an observed question that cannot be adopted disabled', () => {
    const t = mount(observedQuestion({ adopt_eligible: false, prose_shape: 'confirm', options: confirmOptions }));
    expect(screen.getByTestId('question-option-go_ahead')).toBeDisabled();
    t.done();
  });
});

describe('QuestionCard (the four kinds of ask)', () => {
  it('confirm: Go ahead is the one primary with No beside it, the recommendation is quoted, and each sends its option', async () => {
    const q = managed({ prose_shape: 'confirm', options: confirmOptions, recommendation: 'go_ahead' });
    const t = mount(q);

    expect(screen.getByTestId('question-kind')).toHaveTextContent('Confirm');
    expect(screen.getByTestId('question-recommendation')).toHaveTextContent('Claude recommends');
    expect(screen.getByTestId('question-recommendation')).toHaveTextContent('I recommend pushing the tag after CI.');
    const row = screen.getByTestId('question-action-row');
    expect(row.querySelectorAll('[data-primary]')).toHaveLength(1);
    expect(row.querySelectorAll('.sy-btn-primary')).toHaveLength(1);
    expect(screen.getByTestId('question-option-go_ahead')).toHaveTextContent('Go ahead');
    expect(screen.getByTestId('question-option-no')).toHaveTextContent('No');
    // In a chat "Discuss in a side chat" sits beside the typed answer.
    expect(screen.getByTestId('question-reply')).toContainElement(screen.getByTestId('question-discuss'));
    expect(screen.getByTestId('question-discuss')).not.toBeDisabled();
    expect(screen.getByTestId('question-reply-input')).toHaveAttribute('placeholder', 'Or type your own answer…');
    // Inline in a chat, the agent's message starts collapsed (transcript is above).
    expect(screen.getByTestId('question-context-toggle')).toHaveAttribute('aria-expanded', 'false');

    await fireEvent.click(screen.getByTestId('question-option-go_ahead'));
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith(q.id, { option_id: 'go_ahead' }));
    t.done();

    const t2 = mount(q);
    await fireEvent.click(screen.getByTestId('question-option-no'));
    await waitFor(() => expect(t2.answer).toHaveBeenCalledWith(q.id, { option_id: 'no' }));
    t2.done();
  });

  it('detail layout opens full context, splits very long messages, and lazy-loads earlier turns', async () => {
    const longContext = `${'Earlier explanation line for the decision.\n'.repeat(90)}\n## Recommendation\n\n${'Recent option detail line.\n'.repeat(55)}Which do you want?`;
    const q = managed({ prose_shape: 'confirm', options: confirmOptions, context: longContext });
    const t = mount(q, { layout: 'detail' });
    const turnsSpy = vi.spyOn(t.app.api, 'getQuestionTurns').mockResolvedValue({
      available: true,
      turns: [
        { role: 'user', text: 'Redesign the sign-in dialog' },
        { role: 'assistant', text: 'I built mockups A and B.' },
      ],
    });

    // In the Decisions dialog, context starts open even for a confirm.
    expect(screen.getByTestId('question-context-toggle')).toHaveAttribute('aria-expanded', 'true');
    const expandBtn = screen.getByTestId('question-context-expand-earlier');
    expect(expandBtn).toHaveTextContent('Show earlier in this message');
    expect(screen.getByTestId('question-context')).toHaveTextContent('Recommendation');
    expect(screen.getByTestId('question-context')).not.toHaveTextContent('Earlier explanation line');

    // Expanding reveals the earlier part of the message in place.
    await fireEvent.click(expandBtn);
    expect(screen.getByTestId('question-context')).toHaveTextContent('Earlier explanation line');

    // Clicking "Show earlier turns" fetches preceding turns on demand.
    await fireEvent.click(screen.getByTestId('question-earlier-turns-toggle'));
    await waitFor(() => expect(turnsSpy).toHaveBeenCalledWith(q.id));
    await waitFor(() => expect(screen.getAllByTestId('question-earlier-turn')).toHaveLength(2));
    expect(screen.getByTestId('question-earlier-turns')).toHaveTextContent('Redesign the sign-in dialog');
    expect(screen.getByTestId('question-earlier-turns')).toHaveTextContent('I built mockups A and B.');

    t.done();
  });

  it('confirm: what is typed goes along with the clicked option as a note', async () => {
    const q = managed({ prose_shape: 'confirm', options: confirmOptions });
    const t = mount(q);

    await fireEvent.input(screen.getByTestId('question-reply-input'), { target: { value: 'but squash it first' } });
    await fireEvent.click(screen.getByTestId('question-option-go_ahead'));
    await waitFor(() =>
      expect(t.answer).toHaveBeenCalledWith(q.id, { option_id: 'go_ahead', text: 'but squash it first' }),
    );

    t.done();
  });

  it('choice: one button per option with its label verbatim, the recommended one primary and marked', async () => {
    const q = managed({
      prose_shape: 'choice',
      prompt: 'Which store for the rate limiter?',
      agent: 'codex',
      options: choiceOptions,
    });
    const t = mount(q);

    expect(screen.getByTestId('question-kind')).toHaveTextContent('Choice');
    for (const o of choiceOptions) {
      expect(screen.getByTestId(`question-option-${o.id}`)).toHaveTextContent(o.label);
    }
    expect(screen.getByTestId('question-option-option_1')).toHaveClass('sy-btn-primary');
    expect(screen.getByTestId('question-option-option_2')).not.toHaveClass('sy-btn-primary');
    expect(screen.getAllByTestId('question-option-recommended')).toHaveLength(1);
    expect(screen.getByTestId('question-option-recommended')).toHaveTextContent('Recommended by Codex');
    expect(screen.getByTestId('question-reply-input')).toHaveAttribute('placeholder', 'Or something else…');

    await fireEvent.click(screen.getByTestId('question-option-option_2'));
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith(q.id, { option_id: 'option_2' }));

    t.done();
  });

  it('open: the typed answer leads, and You decide sends its option', async () => {
    const q = managed({ prose_shape: 'open', prompt: 'What should the empty board say?', options: youDecide });
    const t = mount(q);

    expect(screen.getByTestId('question-kind')).toHaveTextContent('Question');
    expect(screen.getByTestId('question-reply-send')).toHaveClass('sy-btn-primary');
    expect(screen.getByTestId('question-option-you_decide')).toHaveTextContent('You decide');
    expect(screen.getByTestId('question-option-you_decide')).not.toHaveClass('sy-btn-primary');
    // Nothing else to go on: the end of the agent's message is open.
    expect(screen.getByTestId('question-context-toggle')).toHaveAttribute('aria-expanded', 'true');

    await fireEvent.input(screen.getByTestId('question-reply-input'), { target: { value: 'Nothing here yet' } });
    await fireEvent.click(screen.getByTestId('question-reply-send'));
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith(q.id, { text: 'Nothing here yet' }));
    t.done();

    const t2 = mount(q);
    await fireEvent.click(screen.getByTestId('question-option-you_decide'));
    await waitFor(() => expect(t2.answer).toHaveBeenCalledWith(q.id, { option_id: 'you_decide' }));
    t2.done();
  });

  it('a permission and an ask_user question use the same anatomy', () => {
    const t = mount(
      managed({
        id: 'q-perm',
        kind: 'permission',
        source: 'elicitation',
        prose_rule: undefined,
        prompt: 'Run the tests?',
        allow_text: false,
        options: [
          { id: 'allow', label: 'Allow', kind: 'allow_once' },
          { id: 'always', label: 'Always allow', kind: 'allow_always' },
          { id: 'deny', label: 'Deny', kind: 'reject_once' },
        ],
      }),
      { layout: 'detail' },
    );

    expect(screen.getByTestId('question-kind')).toHaveTextContent('Permission');
    expect(screen.getByTestId('question-option-allow')).toHaveAttribute('data-primary');
    const labels = [...screen.getByTestId('question-action-row').querySelectorAll('button')].map((b) =>
      b.getAttribute('data-testid'),
    );
    expect(labels).toEqual([
      'question-option-allow',
      'question-option-always',
      'question-option-deny',
      'question-discuss',
    ]);
    expect(screen.queryByTestId('question-reply-input')).not.toBeInTheDocument();
    expect(screen.getByTestId('question-footer')).toBeInTheDocument();

    t.done();
  });
});

describe('QuestionCard (multi: any of the listed items)', () => {
  const multi = (over: Partial<QuestionView> = {}) =>
    managed({ prose_shape: 'multi', prompt: 'Which of these should I do?', agent: 'codex', options: multiOptions, ...over });

  it('one labelled checkbox per item in a group named by the ask, a recommended one marked but not ticked', () => {
    const t = mount(multi());

    expect(screen.getByTestId('question-kind')).toHaveTextContent('Pick any');
    const group = screen.getByRole('group', { name: 'Pick any: Which of these should I do?' });
    const boxes = within(group).getAllByRole('checkbox');
    expect(boxes).toHaveLength(3);
    for (const o of multiOptions) {
      expect(screen.getByLabelText(new RegExp(`^${o.label}`))).toBe(screen.getByTestId(`question-check-${o.id}`));
    }
    for (const box of boxes) expect(box).not.toBeChecked();
    expect(screen.getAllByTestId('question-option-recommended')).toHaveLength(1);
    expect(screen.getByTestId('question-option-recommended')).toHaveTextContent('Recommended by Codex');
    expect(screen.queryByTestId('question-option-option_1')).not.toBeInTheDocument();
    expect(screen.getByTestId('question-reply-input')).toHaveAttribute('placeholder', 'Add a note, or type your own answer…');

    t.done();
  });

  it('Send is off until a box is ticked, and posts the ticked ids in the question’s order', async () => {
    const q = multi();
    const t = mount(q);

    const send = screen.getByTestId('question-send-picked');
    expect(send).toBeDisabled();
    await fireEvent.click(screen.getByTestId('question-check-option_3'));
    await fireEvent.click(screen.getByTestId('question-check-option_1'));
    flush();
    expect(send).toBeEnabled();
    expect(screen.getByTestId('question-picked-count')).toHaveTextContent('2 of 3');
    await fireEvent.click(screen.getByTestId('question-check-option_1'));
    await fireEvent.click(screen.getByTestId('question-check-option_2'));
    flush();
    expect(screen.getByTestId('question-check-option_1')).not.toBeChecked();

    await fireEvent.click(send);
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith(q.id, { option_ids: ['option_2', 'option_3'] }));

    t.done();
  });

  it('sends what is typed with the ticked items, and typed text alone as a free-text answer', async () => {
    const q = multi();
    const t = mount(q);
    await fireEvent.click(screen.getByTestId('question-check-option_2'));
    await fireEvent.input(screen.getByTestId('question-reply-input'), { target: { value: 'on a branch' } });
    await fireEvent.click(screen.getByTestId('question-send-picked'));
    await waitFor(() =>
      expect(t.answer).toHaveBeenCalledWith(q.id, { option_ids: ['option_2'], text: 'on a branch' }),
    );
    t.done();

    const t2 = mount(q);
    await fireEvent.input(screen.getByTestId('question-reply-input'), { target: { value: 'none of them' } });
    expect(screen.getByTestId('question-send-picked')).toBeDisabled();
    await fireEvent.click(screen.getByTestId('question-reply-send'));
    await waitFor(() => expect(t2.answer).toHaveBeenCalledWith(q.id, { text: 'none of them' }));
    t2.done();
  });

  it('an observed session’s multi goes through adopt-reply', async () => {
    const q = observedQuestion({ prose_shape: 'multi', options: multiOptions });
    const t = mount(q);
    const adoptSpy = vi
      .spyOn(t.app.api, 'adoptReplyQuestion')
      .mockResolvedValue({ question: { ...q, status: 'answered' } });

    expect(screen.getByTestId('question-send-picked')).toHaveTextContent('Adopt and send');
    await fireEvent.click(screen.getByTestId('question-check-option_3'));
    await fireEvent.click(screen.getByTestId('question-check-option_1'));
    await fireEvent.click(screen.getByTestId('question-send-picked'));
    await waitFor(() =>
      expect(adoptSpy).toHaveBeenCalledWith(q.id, {
        option_id: undefined,
        option_ids: ['option_1', 'option_3'],
        text: undefined,
        force_stop: undefined,
      }),
    );
    expect(t.answer).not.toHaveBeenCalled();

    t.done();
  });

  it('an answered multi’s receipt shows the joined labels', () => {
    const t = mount(
      multi({
        status: 'answered',
        answer: {
          option_ids: ['option_1', 'option_3'],
          label: 'Fix the flaky test; Update the changelog',
          by: { actor: 'user' },
          at: new Date().toISOString(),
          delivered_at: new Date().toISOString(),
        },
      }),
    );

    expect(screen.getByTestId('question-receipt')).toHaveTextContent('Fix the flaky test; Update the changelog');

    t.done();
  });
});

describe('QuestionCard (stakes)', () => {
  it('marks a prose question whose yes is not routine, and no other', () => {
    const elevated = mount(managed({ prose_shape: 'confirm', options: confirmOptions, prose_stakes: 'elevated' }));
    const chip = screen.getByTestId('question-stakes');
    expect(chip).toHaveTextContent('elevated');
    expect(chip).toHaveAttribute('title', 'Elevated stakes: a yes could publish, delete or spend something');
    expect(chip).toHaveTextContent('Elevated stakes: a yes could publish, delete or spend something');
    // Beside the kind chip.
    expect(screen.getByTestId('question-kind').nextElementSibling).toBe(chip);
    elevated.done();

    const routine = mount(managed({ prose_shape: 'confirm', options: confirmOptions, prose_stakes: 'routine' }));
    expect(screen.queryByTestId('question-stakes')).not.toBeInTheDocument();
    routine.done();

    const notProse = mount(
      managed({ source: 'ask_user', prose_rule: undefined, options: [{ id: 'yes', label: 'Yes' }] }),
    );
    expect(screen.queryByTestId('question-stakes')).not.toBeInTheDocument();
    notProse.done();
  });
});

describe('QuestionCard (keyboard, in the Decisions dialog)', () => {
  const key = (init: KeyboardEventInit, target: Element = document.body) =>
    fireEvent.keyDown(target, { bubbles: true, ...init });

  it('a multi: 1-9 tick and untick its items and Enter sends the ones ticked, from a checkbox too', async () => {
    const q = managed({ prose_shape: 'multi', options: multiOptions });
    const t = mount(q, { layout: 'detail', shortcuts: true });

    // Nothing ticked: Enter sends nothing.
    key({ key: 'Enter' });
    key({ key: '3' });
    key({ key: '1' });
    key({ key: '2' });
    key({ key: '2' });
    key({ key: '9' });
    flush();
    expect(t.answer).not.toHaveBeenCalled();
    expect(screen.getByTestId('question-check-option_1')).toBeChecked();
    expect(screen.getByTestId('question-check-option_2')).not.toBeChecked();
    expect(screen.getByTestId('question-check-option_3')).toBeChecked();

    key({ key: 'Enter' }, screen.getByTestId('question-check-option_3'));
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith(q.id, { option_ids: ['option_1', 'option_3'] }));

    t.done();
  });

  it('Enter is the primary and N the option that says no; a held key never answers', async () => {
    const q = managed({ prose_shape: 'confirm', options: confirmOptions });
    const t = mount(q, { layout: 'detail', shortcuts: true });

    key({ key: 'Enter', repeat: true });
    key({ key: 'n', repeat: true });
    key({ key: 'Enter', ctrlKey: true });
    expect(t.answer).not.toHaveBeenCalled();

    key({ key: 'Enter' });
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith(q.id, { option_id: 'go_ahead' }));
    t.done();

    const t2 = mount(q, { layout: 'detail', shortcuts: true });
    key({ key: 'N' });
    await waitFor(() => expect(t2.answer).toHaveBeenCalledWith(q.id, { option_id: 'no' }));
    t2.done();
  });

  it('Enter adopts and allows an observed permission prompt, N denies it, and D opens the read-only side chat', async () => {
    const q = observedPermission();
    const adopted = {
      adopt: { ok: true, state: 'adopted' as const, task_id: 'task-ext-1', chat_id: 'chat-new-1', chat_sid: 'cnew01' },
      question: { ...q, chat_id: 'chat-new-1', observed: false, status: 'answered' as const },
    };
    const t = mount(q, { layout: 'detail', shortcuts: true });
    const allowSpy = vi.spyOn(t.app.api, 'adoptReplyQuestion').mockResolvedValue(adopted);

    key({ key: 'd' });
    flush();
    expect(t.app.questions.threadOpen()).toBe(true);
    t.app.questions.threadOpen.set(false);
    flush();
    key({ key: 'Enter', repeat: true });
    expect(allowSpy).not.toHaveBeenCalled();
    key({ key: 'Enter' });
    await waitFor(() =>
      expect(allowSpy).toHaveBeenCalledWith(q.id, { option_id: 'observed_allow', text: undefined, force_stop: undefined }),
    );
    expect(t.answer).not.toHaveBeenCalled();
    t.done();

    const t2 = mount(q, { layout: 'detail', shortcuts: true });
    const denySpy = vi.spyOn(t2.app.api, 'adoptReplyQuestion').mockResolvedValue(adopted);
    key({ key: 'n' });
    await waitFor(() =>
      expect(denySpy).toHaveBeenCalledWith(q.id, { option_id: 'observed_deny', text: undefined, force_stop: undefined }),
    );
    t2.done();
  });

  it('1-9 pick a choice’s options and D opens the side chat', async () => {
    const q = managed({ prose_shape: 'choice', options: choiceOptions });
    const t = mount(q, { layout: 'detail', shortcuts: true });

    key({ key: '9' });
    expect(t.answer).not.toHaveBeenCalled();
    key({ key: 'd' });
    flush();
    expect(t.app.questions.threadOpen()).toBe(true);
    key({ key: '3' });
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith(q.id, { option_id: 'option_3' }));

    t.done();
  });

  it('does nothing while typing in a field, and Enter on a button is that button', () => {
    const q = managed({ prose_shape: 'confirm', options: confirmOptions });
    const t = mount(q, { layout: 'detail', shortcuts: true });

    const input = screen.getByTestId('question-reply-input');
    input.focus();
    for (const k of ['n', 'd', 'o', '1', 'Enter']) key({ key: k }, input);
    key({ key: 'Enter' }, screen.getByTestId('question-snooze'));
    flush();
    expect(t.answer).not.toHaveBeenCalled();
    expect(t.app.questions.threadOpen()).toBe(false);

    t.done();
  });

  it('answers to no keys without shortcuts (the card in a chat)', () => {
    const q = managed({ prose_shape: 'confirm', options: confirmOptions });
    const t = mount(q);

    key({ key: 'Enter' });
    key({ key: 'n' });
    expect(t.answer).not.toHaveBeenCalled();
    expect(screen.getByTestId('question-open-queue')).toBeInTheDocument();

    t.done();
  });

  it('keeps what is asked in the scrolling part and every action in the pinned part, in order', () => {
    const q = managed({ prose_shape: 'confirm', options: confirmOptions });
    const t = mount(q, { layout: 'detail', shortcuts: true });

    const card = screen.getByTestId('question-card');
    expect(card).toHaveAttribute('data-layout', 'detail');
    const scroll = screen.getByTestId('question-scroll');
    const actions = screen.getByTestId('question-actions');
    expect([...card.children]).toEqual([scroll, actions]);
    expect(scroll).toContainElement(screen.getByTestId('question-title'));
    expect(scroll).toContainElement(screen.getByTestId('question-recommendation'));
    // Pinned at the bottom on a phone: the primary first, No and Discuss beside it, the
    // typed answer, then the three quiet links.
    expect([...actions.children].map((el) => el.getAttribute('data-testid'))).toEqual([
      'question-action-row',
      'question-reply',
      'question-footer',
    ]);
    expect(
      [...screen.getByTestId('question-action-row').children].map(
        (el) => el.getAttribute('data-testid') ?? el.querySelector('[data-testid]')?.getAttribute('data-testid'),
      ),
    ).toEqual(['question-option-go_ahead', 'question-option-no', 'question-discuss']);
    expect(
      [...screen.getByTestId('question-footer').querySelectorAll('button')].map((b) => b.getAttribute('data-testid')),
    ).toEqual(['question-snooze', 'question-delegate', 'question-dismiss']);
    expect(screen.getByTestId('question-blocked')).toHaveTextContent(/waiting/);

    t.done();
  });
});
