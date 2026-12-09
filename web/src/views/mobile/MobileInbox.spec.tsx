import { render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import { AppContext, createAppContainer } from '../../core/app-context';
import { AGENT_EVENT } from '../../core/models/agent-chat.models';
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
});
