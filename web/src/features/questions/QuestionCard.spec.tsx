import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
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

describe('QuestionCard (observed external sessions)', () => {
  it('renders observed prose question with Adopt & reply and Not waiting on me, hiding Ask/Delegate', () => {
    const app = createAppContainer({ hostWindow: null });
    const q = observedQuestion();
    app.questions.apply(q);
    flush();

    const { unmount } = render(() => (
      <AppContext value={app}>
        <QuestionCard question={q} />
      </AppContext>
    ));

    expect(screen.getByTestId('question-observed-badge')).toHaveTextContent('observed');
    expect(screen.getByTestId('question-title')).toHaveTextContent('Should I push the 0.72.0 tag now?');
    expect(screen.getByTestId('question-adopt-input')).toBeInTheDocument();
    expect(screen.getByTestId('question-adopt-reply')).toHaveTextContent('Adopt & reply');
    expect(screen.getByTestId('question-dismiss')).toHaveTextContent('Not waiting on me');
    expect(screen.queryByTestId('question-ask')).not.toBeInTheDocument();
    expect(screen.queryByTestId('question-delegate')).not.toBeInTheDocument();

    unmount();
    app.dispose();
  });

  it('handles 409 busy conflict on Adopt & reply and retries with force_stop=true', async () => {
    const app = createAppContainer({ hostWindow: null });
    const q = observedQuestion();
    app.questions.apply(q);
    flush();

    const adoptSpy = vi
      .spyOn(app.api, 'adoptReplyQuestion')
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

    const { unmount } = render(() => (
      <AppContext value={app}>
        <QuestionCard question={app.questions.question(q.id) ?? q} />
      </AppContext>
    ));

    const input = screen.getByTestId('question-adopt-input') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'Go ahead' } });
    await fireEvent.click(screen.getByTestId('question-adopt-reply'));

    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(1, q.id, { text: 'Go ahead', force_stop: undefined });
      expect(screen.getByTestId('question-adopt-conflict')).toHaveTextContent('PID 4242');
      expect(screen.getByTestId('question-adopt-conflict')).toHaveTextContent('2 active background jobs');
    });

    await fireEvent.click(screen.getByTestId('question-adopt-force'));

    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(2, q.id, { text: 'Go ahead', force_stop: true });
      expect(app.questions.question(q.id)?.status).toBe('answered');
    });

    unmount();
    app.dispose();
  });

  it('reports an Adopt & reply the hub refused without a live conflict, and offers no Stop CLI', async () => {
    const app = createAppContainer({ hostWindow: null });
    const q = observedQuestion();
    app.questions.apply(q);
    flush();
    // A 409 with only an error: the question closed meanwhile, or its machine is offline.
    const adoptSpy = vi
      .spyOn(app.api, 'adoptReplyQuestion')
      .mockResolvedValueOnce({ error: 'bocabox is not connected' });

    const { unmount } = render(() => (
      <AppContext value={app}>
        <QuestionCard question={q} />
      </AppContext>
    ));

    const input = screen.getByTestId('question-adopt-input') as HTMLInputElement;
    await fireEvent.input(input, { target: { value: 'Go ahead' } });
    await fireEvent.click(screen.getByTestId('question-adopt-reply'));

    await waitFor(() => {
      expect(adoptSpy).toHaveBeenCalledTimes(1);
      expect(app.questions.error()).toBe('bocabox is not connected');
    });
    expect(screen.queryByTestId('question-adopt-conflict')).not.toBeInTheDocument();
    expect(input.value).toBe('Go ahead');
    expect(screen.getByTestId('question-adopt-reply')).not.toBeDisabled();

    unmount();
    app.dispose();
  });

  it('shows read-only hint and Dismiss for non-adoptable observed prompt', () => {
    const app = createAppContainer({ hostWindow: null });
    const q = observedQuestion({
      id: 'q-obs-2',
      source: 'observed',
      prompt: 'approve Bash',
      adopt_eligible: false,
      observed_client: 'vscode-agent-host',
    });
    app.questions.apply(q);
    flush();

    const { unmount } = render(() => (
      <AppContext value={app}>
        <QuestionCard question={q} />
      </AppContext>
    ));

    expect(screen.getByTestId('question-observed-badge')).toHaveTextContent('observed (VS Code)');
    expect(screen.getByTestId('question-observed-readonly')).toHaveTextContent('Started in VS Code');
    expect(screen.queryByTestId('question-adopt-reply')).not.toBeInTheDocument();
    expect(screen.getByTestId('question-dismiss')).toHaveTextContent('Dismiss');

    unmount();
    app.dispose();
  });
});

const confirmOptions = [
  { id: 'go_ahead', label: 'Go ahead', consequence: 'I recommend pushing the tag after CI.', recommended: true },
  { id: 'no', label: 'No', consequence: 'Tells the agent not to, and to wait for your next instruction.' },
];

describe('QuestionCard (prose question options)', () => {
  it('answers a managed prose confirm with the clicked option, and still offers a typed answer and Ask about this', async () => {
    const app = createAppContainer({ hostWindow: null });
    const q = observedQuestion({
      id: 'q-prose-1',
      chat_id: 'chat-1',
      chat_sid: 'c1',
      observed: false,
      adopt_eligible: false,
      prose_rule: 'question_mark',
      prose_shape: 'confirm',
      options: confirmOptions,
      recommendation: 'go_ahead',
    });
    app.questions.apply(q);
    flush();
    const answerSpy = vi.spyOn(app.api, 'answerQuestion').mockResolvedValueOnce({ ...q, status: 'answered' });

    const { unmount } = render(() => (
      <AppContext value={app}>
        <QuestionCard question={q} />
      </AppContext>
    ));

    expect(screen.getByTestId('question-option-go_ahead')).toHaveTextContent('Go ahead');
    expect(screen.getByTestId('question-option-go_ahead')).toHaveTextContent('Recommended');
    expect(screen.getByTestId('question-option-go_ahead')).toHaveTextContent('I recommend pushing the tag after CI.');
    expect(screen.getByTestId('question-option-no')).toHaveTextContent('No');
    expect(screen.getByTestId('question-other')).toBeInTheDocument();
    expect(screen.getByTestId('question-ask')).toBeInTheDocument();

    await fireEvent.click(screen.getByTestId('question-option-go_ahead'));
    await waitFor(() => {
      expect(answerSpy).toHaveBeenCalledWith(q.id, { option_id: 'go_ahead' });
    });

    unmount();
    app.dispose();
  });

  it("sends an observed prose question's option through Adopt & reply, again with force_stop after a conflict", async () => {
    const app = createAppContainer({ hostWindow: null });
    const q = observedQuestion({ prose_rule: 'question_mark', prose_shape: 'confirm', options: confirmOptions });
    app.questions.apply(q);
    flush();
    const adoptSpy = vi
      .spyOn(app.api, 'adoptReplyQuestion')
      .mockResolvedValueOnce({
        adopt: { ok: false, state: 'conflict', task_id: 'task-ext-1', live: true, pid: 4242, status: 'idle', can_stop: true },
        error: 'This session is currently active (PID 4242).',
      })
      .mockResolvedValueOnce({
        adopt: { ok: true, state: 'adopted', task_id: 'task-ext-1', chat_id: 'chat-new-1', chat_sid: 'cnew01' },
        question: { ...q, chat_id: 'chat-new-1', observed: false, status: 'answered' },
      });

    const { unmount } = render(() => (
      <AppContext value={app}>
        <QuestionCard question={app.questions.question(q.id) ?? q} />
      </AppContext>
    ));

    expect(screen.getByTestId('question-option-go_ahead')).not.toBeDisabled();
    await fireEvent.click(screen.getByTestId('question-option-go_ahead'));
    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(1, q.id, { option_id: 'go_ahead', text: undefined, force_stop: undefined });
      expect(screen.getByTestId('question-adopt-conflict')).toBeInTheDocument();
    });
    expect(screen.getByTestId('question-adopt-force')).not.toBeDisabled();
    await fireEvent.click(screen.getByTestId('question-adopt-force'));
    await waitFor(() => {
      expect(adoptSpy).toHaveBeenNthCalledWith(2, q.id, { option_id: 'go_ahead', text: undefined, force_stop: true });
      expect(app.questions.question(q.id)?.status).toBe('answered');
    });

    unmount();
    app.dispose();
  });

  it('leaves the options of an observed question that cannot be adopted disabled', () => {
    const app = createAppContainer({ hostWindow: null });
    const q = observedQuestion({ adopt_eligible: false, prose_shape: 'confirm', options: confirmOptions });
    app.questions.apply(q);
    flush();

    const { unmount } = render(() => (
      <AppContext value={app}>
        <QuestionCard question={q} />
      </AppContext>
    ));

    expect(screen.getByTestId('question-option-go_ahead')).toBeDisabled();

    unmount();
    app.dispose();
  });
});
