import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { ChatStatus } from '../../core/models/agent-chat.models';
import type { ChatSession, Worker } from '../../core/models/syre.models';
import { claudeAccount, fleetAccount } from '../../testing/agent-chat.fixtures';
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
  approval_mode: 'auto',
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
    // The hub's side of creating a chat; the store's own create runs for real.
    vi.spyOn(app.api, 'createAgentChat').mockImplementation(async (req) => ({
      ...sampleChat,
      id: `c-new-${++created}`,
      sid: `cn${created}`,
      title: req.title || 'New session',
      title_source: req.title_source || 'default',
      status: 'ready',
      fleet_tools: req.fleet_tools ?? true,
    }));
    app.agentAccounts.apply([fleetAccount(claudeAccount(), 'w-1')]);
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
    await waitFor(() => expect(app.orchestrator.activeSessionId()).toBe('c-new-2'));
    flush();

    expect(app.agentChat.close).toHaveBeenCalledWith('c-1');
    expect(app.api.createAgentChat).toHaveBeenCalledWith(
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
    expect(app.api.createAgentChat).not.toHaveBeenCalled();

    setStatus('done');
    await waitFor(() => expect(app.api.createAgentChat).toHaveBeenCalledTimes(1));
    expect(app.agentChat.close).toHaveBeenCalledWith('c-1');
    unmount();
  });

  it('falls back to a draft when the hub refuses the new chat', async () => {
    setStatus('idle');
    vi.mocked(app.api.createAgentChat).mockRejectedValueOnce(new Error('hub down'));
    const draft = vi.spyOn(app.orchestrator, 'startDraft');
    const { unmount } = mount();

    screen.getByTestId('new-chat').click();
    await waitFor(() => expect(draft).toHaveBeenCalledTimes(1));
    expect(app.agentChat.errorOf('')).toBe('Could not start a new chat: hub down');
    unmount();
  });

  it('keeps the first message of a new chat in the composer when it cannot be sent (F4)', async () => {
    localStorage.setItem('syre.composer.last', JSON.stringify({ workerId: 'w-1', accountId: claudeAccount().id }));
    app.fleet.upsertWorker({ id: 'w-1', name: 'box', status: 'online', agents: ['claude'] } as unknown as Worker);
    app.orchestrator.activeSessionId.set('');
    flush();
    const { unmount } = mount();
    const input = (await screen.findByTestId('composer-input')) as HTMLTextAreaElement;
    input.value = 'Fix the flaky test';
    fireEvent.input(input);
    flush();
    // The socket is not open, so the first message cannot go out.
    fireEvent.keyDown(input, { key: 'Enter' });
    await waitFor(() => expect(app.api.createAgentChat).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(app.agentChat.errorOf('')).toContain('still in the composer'));
    flush();
    expect(document.body.textContent).toContain('still in the composer');
    flush();
    expect(app.orchestrator.activeSessionId()).toBe('');
    expect((screen.getByTestId('composer-input') as HTMLTextAreaElement).value).toBe('Fix the flaky test');
    unmount();
    localStorage.removeItem('syre.composer.last');
  });

  it('opens a draft when the stored last selection is "null" (F12)', async () => {
    localStorage.setItem('syre.composer.last', 'null');
    app.orchestrator.activeSessionId.set('');
    flush();
    const { unmount } = mount();
    expect(await screen.findByTestId('composer-input')).toBeTruthy();
    unmount();
    localStorage.removeItem('syre.composer.last');
  });
});
