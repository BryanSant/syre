import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { Show, createSignal, flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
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
      source: 'orchestrator',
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

  it('answers a permission once for a held key, never on its auto-repeat', () => {
    const app = createAppContainer({ hostWindow: null });
    const now = new Date().toISOString();
    app.questions.apply({
      id: 'q-p',
      sid: 'qnp001',
      chat_id: 'c-1',
      source: 'orchestrator',
      kind: 'permission',
      status: 'open',
      prompt: 'Run the tests?',
      options: [
        { id: 'allow', label: 'Allow', kind: 'allow_once' },
        { id: 'deny', label: 'Deny', kind: 'reject_once' },
      ],
      allow_text: false,
      messages: [],
      ask_count: 1,
      blocked_since: now,
      created_at: now,
      updated_at: now,
    });
    flush();
    const pick = vi.spyOn(app.questions, 'pick').mockResolvedValue(true);
    app.decisions.open('q:q-p');
    flush();
    const { unmount } = render(() => (
      <AppContext value={app}>
        <DecisionsDialog />
      </AppContext>
    ));

    fireEvent.keyDown(document, { key: 'y', repeat: true });
    expect(pick).not.toHaveBeenCalled();
    fireEvent.keyDown(document, { key: 'y' });
    expect(pick).toHaveBeenCalledTimes(1);

    unmount();
    app.dispose();
  });
});
