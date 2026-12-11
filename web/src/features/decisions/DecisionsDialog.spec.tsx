import { fireEvent, render, screen, waitFor, within } from '@solidjs/testing-library';
import { Show, createSignal, flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import type { QuestionView } from '../../core/models/question.models';
import type { Task } from '../../core/models/syre.models';
import { ModalDialog } from '../../shared/ModalDialog';
import { DecisionsDialog } from './DecisionsDialog';

describe('DecisionsDialog and ModalDialog focus restoration', () => {
  it('renders full ReviewPanel (acceptance, receipts, review-delivery-action) inside decision-review', async () => {
    const app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.api, 'getTaskEvents').mockResolvedValue({ events: [] });
    vi.spyOn(app.api, 'getTaskAcceptance').mockResolvedValue({
      source: 'prompt',
      items: [{ text: 'mention the new modes', done: false }],
    });
    vi.spyOn(app.api, 'getTaskDelivery').mockResolvedValue({
      mode: 'direct',
      merge_style: 'squash',
      branch: 'syre/e2e-direct',
      default_branch: 'main',
      has_remote: true,
      has_forge: false,
      can_push: true,
      approve_label: 'Approve → squash-merge into main and push',
    });

    const task: Task = {
      id: 'task-rev-1',
      sid: 'trev01',
      worker_id: 'w1',
      agent: 'mock',
      mode: 'oneshot',
      origin: 'direct',
      status: 'completed',
      prompt: 'Add the changelog entry\n- mention the new modes',
      title: 'Add the changelog entry',
      summary: 'Mock agent finished cleanly',
      git_summary_json: JSON.stringify({ dirty_files: ['CHANGELOG.md'] }),
      created_at: new Date().toISOString(),
      completed_at: new Date().toISOString(),
    } as unknown as Task;

    app.fleet.upsertTask(task);
    flush();

    const entry = app.decisions.entryFor('task-rev-1');
    expect(entry?.kind).toBe('review');
    app.decisions.open(entry!.key);
    flush();

    const { unmount } = render(() => (
      <AppContext value={app}>
        <DecisionsDialog />
      </AppContext>
    ));

    const panel = screen.getByTestId('review-panel');
    await waitFor(() => {
      expect(panel).toHaveTextContent('mention the new modes');
      expect(screen.getByTestId('review-receipts')).toHaveTextContent('CHANGELOG.md');
      expect(screen.getByTestId('review-delivery-action')).toHaveTextContent(
        'Approve → squash-merge into main and push',
      );
    });

    unmount();
    app.dispose();
  });

  it('restores focus to the opener button when DecisionsDialog closes via Escape (Show unmount)', async () => {
    const app = createAppContainer({ hostWindow: null });
    app.questions.apply({
      id: 'q-1',
      sid: 'qn128a',
      chat_id: 'c-1',
      source: 'ask_user',
      kind: 'question',
      status: 'open',
      prompt: 'Accept the shortened exit criteria?',
      options: [
        { id: 'option_1', label: 'Yes' },
        { id: 'option_2', label: 'No' },
      ],
      allow_text: true,
      messages: [],
      ask_count: 1,
      blocked_since: new Date().toISOString(),
      created_at: new Date().toISOString(),
      updated_at: new Date().toISOString(),
    });
    flush();

    const { unmount } = render(() => (
      <AppContext value={app}>
        <div>
          <button
            type="button"
            data-testid="decision-item"
            data-question="qn128a"
            onClick={() => app.decisions.open('q:q-1')}
          >
            Open decision
          </button>
          <Show when={app.decisions.isOpen()}>
            <DecisionsDialog />
          </Show>
        </div>
      </AppContext>
    ));

    const opener = screen.getByTestId('decision-item');
    opener.focus();
    expect(document.activeElement).toBe(opener);

    fireEvent.click(opener);
    flush();
    expect(screen.getByTestId('questions-panel')).toBeInTheDocument();

    fireEvent.keyDown(document, { key: 'Escape' });
    flush();

    await waitFor(() => {
      expect(screen.queryByTestId('questions-panel')).toBeNull();
      expect(document.activeElement).toBe(opener);
    });

    unmount();
    app.dispose();
  });

  it('restores focus to the trigger when a controlled ModalDialog toggles open false -> true -> false', async () => {
    const [open, setOpen] = createSignal(false);

    const { unmount } = render(() => (
      <div>
        <button type="button" data-testid="controlled-opener" onClick={() => setOpen(true)}>
          Open modal
        </button>
        <ModalDialog open={open()} onOpenChange={setOpen} title="Controlled" testId="ctrl-modal">
          <button type="button" data-dialog-focus="" onClick={() => setOpen(false)}>
            Done
          </button>
        </ModalDialog>
      </div>
    ));

    const opener = screen.getByTestId('controlled-opener');
    opener.focus();
    expect(document.activeElement).toBe(opener);

    fireEvent.click(opener);
    flush();
    expect(screen.getByTestId('ctrl-modal')).toBeInTheDocument();

    setOpen(false);
    flush();

    await waitFor(() => {
      expect(screen.queryByTestId('ctrl-modal')).toBeNull();
      expect(document.activeElement).toBe(opener);
    });

    unmount();
  });
});

const T0 = Date.now();
const ago = (minutes: number) => new Date(T0 - minutes * 60_000).toISOString();

function question(id: string, minutesAgo: number, over: Partial<QuestionView> = {}): QuestionView {
  return {
    id,
    sid: `s${id}`,
    chat_id: `chat-${id}`,
    chat_title: `Session ${id}`,
    project_name: 'syre',
    machine_name: 'desk',
    agent: 'claude',
    source: 'prose',
    kind: 'question',
    status: 'open',
    prompt: `Ask ${id}?`,
    allow_text: true,
    messages: [],
    ask_count: 1,
    blocked_since: ago(minutesAgo),
    created_at: ago(minutesAgo),
    updated_at: ago(minutesAgo),
    ...over,
  };
}

const confirm = (id: string, minutesAgo: number, over: Partial<QuestionView> = {}) =>
  question(id, minutesAgo, {
    prose_shape: 'confirm',
    options: [
      { id: 'go_ahead', label: 'Go ahead', consequence: `Do ${id}.`, recommended: true },
      { id: 'no', label: 'No' },
    ],
    ...over,
  });

function mountDialog(questions: QuestionView[], openOn?: string) {
  const app = createAppContainer({ hostWindow: null });
  for (const q of questions) app.questions.apply(q);
  flush();
  const answer = vi
    .spyOn(app.api, 'answerQuestion')
    .mockImplementation((id) => Promise.resolve({ ...app.questions.question(id)!, status: 'answered' }));
  if (openOn === 'batch') app.decisions.openBatch();
  else app.decisions.open(openOn);
  flush();
  const view = render(() => (
    <AppContext value={app}>
      <DecisionsDialog />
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

const rows = () => screen.getAllByTestId('decision-item').map((el) => el.getAttribute('data-question'));
const shown = () => screen.getByTestId('question-card').getAttribute('data-question');

describe('DecisionsDialog (queue and detail)', () => {
  it('lists the queue by project, oldest first, with sessions outside Syre last, and opens on the oldest', () => {
    const t = mountDialog([
      confirm('a', 4),
      question('b', 11, { prose_shape: 'choice', options: [{ id: 'option_1', label: 'Redis' }, { id: 'option_2', label: 'In-process' }] }),
      confirm('c', 2, { project_name: 'kanartist', machine_name: 'linbox', agent: 'grok' }),
      question('d', 30, { observed: true, adopt_eligible: true, chat_id: '', task_id: 'task-d', project_name: '' }),
    ]);

    expect(screen.getByTestId('decisions-need')).toHaveTextContent('4 need you');
    expect(screen.getAllByTestId('decisions-section').map((el) => el.getAttribute('data-section'))).toEqual([
      'syre',
      'kanartist',
      'Outside Syre',
    ]);
    expect(rows()).toEqual(['sb', 'sa', 'sc', 'sd']);
    expect(shown()).toBe('sb');
    expect(screen.getByTestId('decisions-position')).toHaveTextContent('1 of 4');

    const row = screen.getAllByTestId('decision-item')[2];
    expect(row).toHaveTextContent('Ask c?');
    expect(row).toHaveTextContent('Grok · linbox · waiting 2m');
    expect(row).toHaveTextContent('confirm');
    expect(row).toHaveAttribute('aria-label', expect.stringContaining('waiting 2 minutes'));
    expect(screen.getAllByTestId('decision-item')[0]).toHaveAttribute('aria-current', 'true');
    expect(screen.getAllByTestId('decision-item')[3]).toHaveTextContent('Claude in a terminal');

    t.done();
  });

  it('J and K (and the arrows) move through the queue, never while typing in a field', () => {
    const t = mountDialog([confirm('a', 9), confirm('b', 6), confirm('c', 3)]);
    const press = (key: string, target: Element = document.body) => {
      fireEvent.keyDown(target, { key, bubbles: true });
      flush();
    };

    expect(shown()).toBe('sa');
    press('j');
    expect(shown()).toBe('sb');
    press('ArrowDown');
    expect(shown()).toBe('sc');
    press('j');
    expect(shown()).toBe('sc');
    press('K');
    expect(shown()).toBe('sb');
    expect(screen.getByTestId('decisions-position')).toHaveTextContent('2 of 3');

    const input = screen.getByTestId('question-reply-input');
    press('j', input);
    press('k', input);
    expect(shown()).toBe('sb');

    fireEvent.click(screen.getAllByTestId('decision-item')[0]);
    flush();
    expect(shown()).toBe('sa');

    t.done();
  });

  it('answers a permission once for a held key, never on its auto-repeat', async () => {
    const t = mountDialog([
      question('p', 1, {
        source: 'elicitation',
        kind: 'permission',
        prompt: 'Run the tests?',
        allow_text: false,
        options: [
          { id: 'allow', label: 'Allow', kind: 'allow_once' },
          { id: 'deny', label: 'Deny', kind: 'reject_once' },
        ],
      }),
    ]);

    fireEvent.keyDown(document.body, { key: 'Enter', repeat: true, bubbles: true });
    expect(t.answer).not.toHaveBeenCalled();
    fireEvent.keyDown(document.body, { key: 'Enter', bubbles: true });
    await waitFor(() => expect(t.answer).toHaveBeenCalledTimes(1));
    expect(t.answer).toHaveBeenCalledWith('p', { option_id: 'allow' });

    t.done();
  });

  it('moves on to the next decision after an answer, and stays open on a calm empty state after the last', async () => {
    const t = mountDialog([confirm('a', 9), confirm('b', 6)]);

    await fireEvent.click(screen.getByTestId('question-option-go_ahead'));
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith('a', { option_id: 'go_ahead' }));
    // What was sent shows for a moment, then the next one.
    await waitFor(() => expect(screen.getByTestId('question-receipt')).toBeInTheDocument());
    await waitFor(() => expect(shown()).toBe('sb'), { timeout: 3000 });
    expect(screen.getByTestId('decisions-need')).toHaveTextContent('1 needs you');
    expect(rows()).toEqual(['sb']);

    await fireEvent.click(screen.getByTestId('question-option-no'));
    await waitFor(() => expect(screen.getByTestId('decisions-empty')).toHaveTextContent('All caught up'), {
      timeout: 3000,
    });
    expect(t.app.decisions.isOpen()).toBe(true);
    expect(screen.getByTestId('decisions-need')).toHaveTextContent('Nothing needs you');

    t.done();
  });
});

describe('DecisionsDialog (side chat)', () => {
  it('stays on an answered decision while its side chat is open, and moves on once it is closed', async () => {
    const t = mountDialog([confirm('a', 9), confirm('b', 6)]);

    fireEvent.keyDown(document.body, { key: 'd', bubbles: true });
    flush();
    expect(screen.getByTestId('side-conversation')).toBeInTheDocument();
    // The side chat takes the queue's place: the dialog keeps its size.
    expect(screen.getByTestId('questions-panel')).toHaveAttribute('data-thread');

    await fireEvent.click(screen.getByTestId('question-option-go_ahead'));
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith('a', { option_id: 'go_ahead' }));
    await new Promise((r) => setTimeout(r, 1500));
    flush();
    expect(shown()).toBe('sa');

    fireEvent.keyDown(document.body, { key: 'Escape', bubbles: true });
    flush();
    expect(screen.queryByTestId('side-conversation')).not.toBeInTheDocument();
    expect(t.app.decisions.isOpen()).toBe(true);
    await waitFor(() => expect(shown()).toBe('sb'), { timeout: 3000 });

    t.done();
  });
});

describe('DecisionsDialog (go ahead on all confirms)', () => {
  const observed = confirm('o', 20, { observed: true, adopt_eligible: true, chat_id: '', task_id: 'task-o' });
  const choice = question('x', 8, {
    prose_shape: 'choice',
    options: [{ id: 'option_1', label: 'Redis' }, { id: 'option_2', label: 'In-process' }],
  });

  it('is offered only for two or more confirms, and never counts an observed session', () => {
    const one = mountDialog([confirm('a', 9), observed, choice]);
    expect(screen.queryByTestId('decisions-batch-open')).not.toBeInTheDocument();
    one.done();

    const t = mountDialog([confirm('a', 9), confirm('b', 6), confirm('c', 3), observed, choice]);
    expect(screen.getByTestId('decisions-batch-open')).toHaveTextContent('Go ahead on all 3 confirms…');
    t.done();
  });

  it('lists each ask before sending, leaves an unticked one out, and reports the one that failed', async () => {
    const t = mountDialog([confirm('a', 9), confirm('b', 6), confirm('c', 3), observed, choice]);
    t.answer.mockImplementation((id) =>
      id === 'c'
        ? Promise.reject(new Error('desk is not connected'))
        : Promise.resolve({ ...t.app.questions.question(id)!, status: 'answered' }),
    );

    await fireEvent.click(screen.getByTestId('decisions-batch-open'));
    flush();
    expect(screen.getAllByTestId('batch-row').map((el) => el.getAttribute('data-question'))).toEqual(['sa', 'sb', 'sc']);
    expect(screen.getByTestId('batch-list')).toHaveTextContent('Ask b?');
    expect(t.answer).not.toHaveBeenCalled();

    await fireEvent.click(screen.getByTestId('batch-check-sb'));
    flush();
    expect(screen.getByTestId('batch-send')).toHaveTextContent('Go ahead on 2');

    await fireEvent.click(screen.getByTestId('batch-send'));
    await waitFor(() => expect(screen.getByTestId('batch-result')).toHaveTextContent('1 sent, 1 not sent'));
    expect(t.answer.mock.calls).toEqual([
      ['a', { option_id: 'go_ahead' }],
      ['c', { option_id: 'go_ahead' }],
    ]);
    expect(screen.getByTestId('batch-failed')).toHaveTextContent('Ask c?');
    expect(screen.getByTestId('batch-failed')).toHaveTextContent('desk is not connected');
    expect(t.app.questions.question('b')?.status).toBe('open');
    expect(t.app.questions.question('o')?.status).toBe('open');

    // Done goes back to what still waits.
    await fireEvent.click(screen.getByTestId('batch-done'));
    flush();
    expect(screen.queryByTestId('decisions-batch')).not.toBeInTheDocument();
    expect(rows()).toEqual(['sx', 'sb', 'sc', 'so']);
    expect(screen.getByTestId('question-card')).toBeInTheDocument();

    t.done();
  });

  it('a multi is answered from its own card with the items ticked, never by the confirm batch', async () => {
    const t = mountDialog([
      question('m', 9, {
        prose_shape: 'multi',
        prose_stakes: 'elevated',
        options: [
          { id: 'option_1', label: 'Tag the release' },
          { id: 'option_2', label: 'Publish the notes' },
        ],
      }),
      confirm('a', 6),
      confirm('b', 3),
    ]);

    expect(screen.getByTestId('decisions-batch-open')).toHaveTextContent('2 confirms');
    expect(shown()).toBe('sm');
    expect(screen.getByTestId('question-kind')).toHaveTextContent('Pick any');
    expect(screen.getByTestId('question-stakes')).toHaveTextContent('elevated');
    const row = screen.getAllByTestId('decision-item')[0];
    expect(row).toHaveTextContent('pick any');
    expect(within(row).getByTestId('decision-stakes-badge')).toHaveTextContent('elevated');
    expect(within(screen.getAllByTestId('decision-item')[1]).queryByTestId('decision-stakes-badge')).toBeNull();

    fireEvent.keyDown(document.body, { key: '2', bubbles: true });
    flush();
    expect(screen.getByTestId('question-check-option_2')).toBeChecked();
    fireEvent.keyDown(document.body, { key: 'Enter', bubbles: true });
    await waitFor(() => expect(t.answer).toHaveBeenCalledWith('m', { option_ids: ['option_2'] }));

    t.done();
  });

  it('Cancel sends nothing', async () => {
    const t = mountDialog([confirm('a', 9), confirm('b', 6)], 'batch');

    expect(screen.getByTestId('decisions-batch')).toHaveTextContent('Go ahead on 2 confirms?');
    await fireEvent.click(screen.getByTestId('batch-cancel'));
    flush();
    expect(t.answer).not.toHaveBeenCalled();
    expect(shown()).toBe('sa');

    t.done();
  });
});
