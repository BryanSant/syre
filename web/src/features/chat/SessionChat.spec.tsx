import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { createSignal, flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { ChatSession } from '../../core/models/syre.models';
import { claudeAccount } from '../../testing/agent-chat.fixtures';
import { SessionChat } from './SessionChat';

const sampleChat: ChatSession = {
  id: 'c-1',
  sid: 'c1',
  title: 'Fix the reconnect loop',
  title_source: 'prompt',
  provider: '',
  backend: 'agent',
  worker_id: 'w-1',
  agent: 'claude',
  account_id: 'claude',
  model: 'claude-sonnet-4-6',
  cwd: '/src/syre',
  project_id: 'p1',
  agent_session_id: 'agy-sess-1',
  status: 'idle',
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
} as ChatSession;

const fresh: ChatSession = {
  ...sampleChat,
  id: 'c-2',
  sid: 'c2',
  title: 'New session',
  title_source: 'default',
  agent_session_id: undefined,
  status: 'ready',
};

describe('SessionChat /clear', () => {
  let app: AppContainer;

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.socket, 'watchChat').mockReturnValue(() => undefined);
    vi.spyOn(app.agentChat, 'open').mockResolvedValue();
    vi.spyOn(app.agentChat, 'close').mockReturnValue(true);
    vi.spyOn(app.ui, 'openInWork').mockImplementation(() => undefined);
    app.agentAccounts.apply([{ ...claudeAccount(), worker_id: 'w-1' }]);
    app.orchestrator.sessions.set([sampleChat]);
    app.workTabs.tabs.set([{ kind: 'session', id: 'c-0' }, { kind: 'session', id: 'c-1' }]);
    flush();
  });

  afterEach(() => {
    app.workTabs.dispose();
    vi.restoreAllMocks();
  });

  const clear = () => {
    const input = screen.getByTestId('composer-input') as HTMLTextAreaElement;
    input.value = '/clear';
    fireEvent.input(input);
    flush();
    fireEvent.keyDown(input, { key: 'Enter' });
  };

  it('detaches the chat and puts a new untitled one with its settings in its tab', async () => {
    const create = vi.spyOn(app.agentChat, 'create').mockResolvedValue(fresh);
    const { unmount } = render(() => (
      <AppContext value={app}>
        <SessionChat chatId="c-1" />
      </AppContext>
    ));

    clear();
    await waitFor(() => expect(app.ui.openInWork).toHaveBeenCalledWith('c2'));

    expect(app.agentChat.close).toHaveBeenCalledWith('c-1');
    expect(create).toHaveBeenCalledWith(
      expect.objectContaining({
        title: '',
        title_source: 'default',
        worker_id: 'w-1',
        agent: 'claude',
        account_id: 'claude',
        cwd: '/src/syre',
        project_id: 'p1',
        fleet_tools: false,
      }),
      { select: false },
    );
    expect(app.workTabs.ids()).toEqual(['c-0', 'c-2']);
    unmount();
  });

  it('opens a new-session draft when the hub refuses', async () => {
    vi.spyOn(app.agentChat, 'create').mockRejectedValue(new Error('no machine'));
    const draft = vi.spyOn(app.ui, 'newSession').mockImplementation(() => undefined);
    const { unmount } = render(() => (
      <AppContext value={app}>
        <SessionChat chatId="c-1" />
      </AppContext>
    ));

    clear();
    await waitFor(() => expect(draft).toHaveBeenCalledTimes(1));
    expect(draft).toHaveBeenCalledWith('chat', null, { workerId: 'w-1', paths: ['/src/syre'] });
    expect(app.agentChat.errorOf('c-1')).toBe('Could not start a new session: no machine');
    unmount();
  });
});

describe('SessionChat on a row that is replaced', () => {
  let app: AppContainer;

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.socket, 'watchChat').mockReturnValue(() => undefined);
    vi.spyOn(app.agentChat, 'open').mockResolvedValue();
    app.agentAccounts.apply([{ ...claudeAccount(), worker_id: 'w-1' }]);
    app.orchestrator.sessions.set([sampleChat]);
    flush();
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('opens and watches the chat once, not on every update of its row', async () => {
    const [row, setRow] = createSignal<ChatSession>(sampleChat);
    const { unmount } = render(() => (
      <AppContext value={app}>
        <SessionChat chatId={row().id} />
      </AppContext>
    ));
    await waitFor(() => expect(app.agentChat.open).toHaveBeenCalledTimes(1));

    // A fleet update: the same chat, a new object, here with a new status.
    setRow({ ...sampleChat, status: 'working' });
    app.orchestrator.sessions.set([{ ...sampleChat, status: 'working' }]);
    flush();
    setRow({ ...sampleChat, status: 'idle' });
    app.orchestrator.sessions.set([{ ...sampleChat }]);
    flush();

    expect(app.agentChat.open).toHaveBeenCalledTimes(1);
    expect(app.socket.watchChat).toHaveBeenCalledTimes(1);
    unmount();
  });

  it('opens the other chat when the row now names another', async () => {
    const other: ChatSession = { ...sampleChat, id: 'c-9', sid: 'c9' };
    const [row, setRow] = createSignal<ChatSession>(sampleChat);
    const { unmount } = render(() => (
      <AppContext value={app}>
        <SessionChat chatId={row().id} />
      </AppContext>
    ));
    await waitFor(() => expect(app.agentChat.open).toHaveBeenCalledWith('c-1'));
    setRow(other);
    flush();
    await waitFor(() => expect(app.agentChat.open).toHaveBeenCalledWith('c-9'));
    expect(app.agentChat.open).toHaveBeenCalledTimes(2);
    unmount();
  });
});
