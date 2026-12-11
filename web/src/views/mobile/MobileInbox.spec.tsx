import { fireEvent, render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import { AGENT_EVENT } from '../../core/models/agent-chat.models';
import type { QuestionView } from '../../core/models/question.models';
import MobileInbox from './MobileInbox';

describe('MobileInbox (wired to full AppContainer)', () => {
  it('renders live fleet state and fine-grained streaming deltas from real stores', () => {
    const app = createAppContainer({ hostWindow: null });
    app.orchestrator.sessions.set([
      {
        id: 'chat-1',
        sid: 'c1ab2c',
        title: 'Refactor auth middleware',
        provider: 'anthropic',
        model: 'claude',
        created_at: new Date().toISOString(),
        updated_at: new Date().toISOString(),
        backend: 'agent',
        worker_id: 'w-1',
        agent: 'claude',
        status: 'working',
        project_id: '',
        fleet_tools: false,
        suspended_by: '',
        keep: false,
      },
    ]);
    flush();

    const { unmount } = render(() => (
      <AppContext value={app}>
        <MobileInbox />
      </AppContext>
    ));

    expect(screen.getByTestId('mobile-banner')).toHaveTextContent('No pending decisions');
    expect(screen.getByTestId('mobile-banner')).toHaveTextContent('1 working');

    // Push a real AgentChatEvent message_delta into AgentChatStore.
    app.agentChat.onEvent({
      chat_id: 'chat-1',
      turn_id: 'turn-1',
      seq: 1,
      kind: AGENT_EVENT.messageDelta,
      at: new Date().toISOString(),
      text: 'All 42 tests passed.',
    });
    flush();

    expect(screen.getByTestId('session-stream-chat-1')).toHaveTextContent('All 42 tests passed.');

    unmount();
    app.dispose();
  });

  it('lists decisions by project like the Decisions queue, and offers the confirm batch at its foot', () => {
    const app = createAppContainer({ hostWindow: null });
    const at = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();
    const confirm = (id: string, minutes: number, over: Partial<QuestionView> = {}): QuestionView => ({
      id,
      sid: `s${id}`,
      chat_id: `chat-${id}`,
      project_name: 'syre',
      machine_name: 'desk',
      agent: 'claude',
      source: 'prose',
      kind: 'question',
      status: 'open',
      prompt: `Ask ${id}?`,
      prose_shape: 'confirm',
      options: [
        { id: 'go_ahead', label: 'Go ahead' },
        { id: 'no', label: 'No' },
      ],
      allow_text: true,
      messages: [],
      ask_count: 1,
      blocked_since: at(minutes),
      created_at: at(minutes),
      updated_at: at(minutes),
      ...over,
    });
    app.questions.apply(confirm('a', 4));
    app.questions.apply(confirm('b', 9, { project_name: 'kanartist' }));
    app.questions.apply(confirm('c', 1, { observed: true, adopt_eligible: true, chat_id: '', task_id: 't-c' }));
    app.questions.apply(
      confirm('m', 2, {
        prose_shape: 'multi',
        prose_stakes: 'elevated',
        options: [
          { id: 'option_1', label: 'Tag the release' },
          { id: 'option_2', label: 'Publish the notes' },
        ],
      }),
    );
    flush();

    const { unmount } = render(() => (
      <AppContext value={app}>
        <MobileInbox />
      </AppContext>
    ));

    expect(screen.getAllByTestId('mobile-decisions-section').map((el) => el.getAttribute('data-section'))).toEqual([
      'kanartist',
      'syre',
      'Outside Syre',
    ]);
    const rows = screen.getAllByTestId('decision-item');
    expect(rows.map((el) => el.getAttribute('data-question'))).toEqual(['sb', 'sa', 'sm', 'sc']);
    expect(rows[1]).toHaveTextContent('Claude · desk · waiting 4m');
    expect(rows[1]).toHaveTextContent('confirm');
    expect(rows[1].querySelector('[data-testid="decision-stakes-badge"]')).toBeNull();
    // A multi: named "pick any", marked when a yes is not routine, and not one of the confirms.
    expect(rows[2]).toHaveTextContent('pick any');
    expect(rows[2].querySelector('[data-testid="decision-stakes-badge"]')).toHaveTextContent('elevated');
    expect(rows[2]).toHaveAccessibleName(/^Pick any .*Elevated stakes: a yes could publish, delete or spend something\.$/);
    expect(screen.getByTestId('mobile-batch-open')).toHaveTextContent('Go ahead on all 2 confirms…');

    fireEvent.click(screen.getByTestId('mobile-batch-open'));
    flush();
    expect(app.decisions.isOpen()).toBe(true);
    expect(app.decisions.batchOpen()).toBe(true);

    unmount();
    app.dispose();
  });
});
