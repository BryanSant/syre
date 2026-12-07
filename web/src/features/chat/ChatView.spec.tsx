import { render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { ChatStatus } from '../../core/models/agent-chat.models';
import type { ChatSession } from '../../core/models/syre.models';
import { claudeAccount } from '../../testing/agent-chat.fixtures';
import { ChatView } from './ChatView';

const sampleChat: ChatSession = {
  id: 'c-1',
  sid: 'cabc12',
  title: 'Orchestrator chat',
  title_source: 'prompt',
  provider: '',
  backend: 'agent',
  worker_id: 'w-1',
  agent: 'claude',
  account_id: 'claude',
  model: 'claude-sonnet-4-6',
  effort: 'medium',
  approval_mode: 'default',
  cwd: '/src/syre',
  fleet_tools: true,
  status: 'idle',
  created_at: new Date().toISOString(),
  updated_at: new Date().toISOString(),
} as ChatSession;

describe('ChatView: + New chat and /clear start an untitled New session', () => {
  let app: AppContainer;
  let seq = 0;

  const setStatus = (status: ChatStatus) => {
    app.agentChat.onEvent({ chat_id: 'c-1', seq: ++seq, kind: 'status', status, at: new Date().toISOString() });
    flush();
  };

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.orchestrator, 'init').mockResolvedValue();
    vi.spyOn(app.api, 'getWorkspaceFolders').mockResolvedValue({ effective: '' } as never);
    vi.spyOn(app.api, 'getChatWorkFolder').mockResolvedValue({ effective: '' } as never);
    vi.spyOn(app.socket, 'watchChat').mockReturnValue(() => undefined);
    vi.spyOn(app.agentChat, 'open').mockResolvedValue();
    vi.spyOn(app.agentChat, 'loadScope').mockResolvedValue();
    vi.spyOn(app.agentChat, 'close').mockReturnValue(true);
    vi.spyOn(app.agentChat, 'cancel').mockReturnValue(true);
    let created = 1;
    vi.spyOn(app.agentChat, 'create').mockImplementation(async (req) => {
      const id = `c-new-${++created}`;
      const next: ChatSession = {
        ...sampleChat,
        id,
        sid: `cn${created}`,
        title: req.title || 'New session',
        title_source: req.title_source || 'default',
        status: 'ready',
        fleet_tools: req.fleet_tools ?? true,
      };
      app.orchestrator.sessions.update((list) => [next, ...list]);
      app.orchestrator.activeSessionId.set(id);
      return next;
    });
    app.agentAccounts.apply([{ ...claudeAccount(), worker_id: 'w-1' }]);
    app.orchestrator.sessions.set([sampleChat]);
    app.orchestrator.activeSessionId.set('c-1');
    flush();
  });

  afterEach(() => vi.restoreAllMocks());

  const mount = () =>
    render(() => (
      <AppContext value={app}>
        <ChatView />
      </AppContext>
    ));

  it('makes the new chat on the hub at once and titles it an italic New session', async () => {
    setStatus('done');
    const { unmount } = mount();
    const button = screen.getByTestId('new-chat') as HTMLButtonElement;
    expect(button.disabled).toBe(false);

    button.click();
    await waitFor(() => expect(app.agentChat.create).toHaveBeenCalledTimes(1));
    flush();

    expect(app.agentChat.close).toHaveBeenCalledWith('c-1');
    expect(app.agentChat.create).toHaveBeenCalledWith(
      expect.objectContaining({ title: '', title_source: 'default', fleet_tools: true, agent: 'claude' }),
    );
    const switcher = screen.getByTestId('chat-switcher');
    expect(switcher.getAttribute('aria-label')).toBe('Chat: New session');
    expect(switcher.querySelector('span.italic')?.textContent?.trim()).toBe('New session');
    // A ready chat with no message yet still shows the welcome.
    expect(screen.getByTestId('chat-empty-watermark')).toBeTruthy();
    unmount();
  });

  it('queues + New chat while a turn runs and starts it when the turn ends', async () => {
    setStatus('working');
    const { unmount } = mount();
    const button = screen.getByTestId('new-chat') as HTMLButtonElement;
    button.click();
    flush();
    // The same button (its tooltip's text changed, the control stays).
    expect(screen.getByTestId('new-chat')).toBe(button);
    expect(button.disabled).toBe(true);
    expect(app.agentChat.close).not.toHaveBeenCalled();
    expect(app.agentChat.create).not.toHaveBeenCalled();

    setStatus('done');
    await waitFor(() => expect(app.agentChat.create).toHaveBeenCalledTimes(1));
    expect(app.agentChat.close).toHaveBeenCalledWith('c-1');
    unmount();
  });

  it('falls back to a draft when the hub refuses the new chat', async () => {
    setStatus('idle');
    vi.mocked(app.agentChat.create).mockRejectedValueOnce(new Error('hub down'));
    const draft = vi.spyOn(app.orchestrator, 'startDraft');
    const { unmount } = mount();

    screen.getByTestId('new-chat').click();
    await waitFor(() => expect(draft).toHaveBeenCalledTimes(1));
    expect(app.agentChat.error()).toBe('Could not start a new chat: hub down');
    unmount();
  });
});
