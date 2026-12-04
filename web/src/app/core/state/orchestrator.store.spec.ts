import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FakeWebSocket } from '../../../testing/fake-websocket';
import { ChatMessage, ChatSession } from '../models/syre.models';
import { ApiClientService } from '../services/api-client.service';
import { SyreSocketService } from '../services/syre-socket.service';
import {
  CHAT_CONNECTION_LOST_ERROR,
  CHAT_NOT_CONNECTED_ERROR,
  OrchestratorStore,
  isOrchestratorChat,
} from './orchestrator.store';

function msg(id: number, session: string, content: string): ChatMessage {
  return { id, session_id: session, role: 'assistant', content, created_at: '' };
}

describe('OrchestratorStore sending state machine', () => {
  let restoreWs: () => void;
  let listChatMessages: ReturnType<typeof vi.fn>;
  let store: OrchestratorStore;
  let socket: SyreSocketService;

  beforeEach(() => {
    vi.useFakeTimers();
    restoreWs = FakeWebSocket.install();
    listChatMessages = vi.fn(async (sid: string) => ({
      messages: [msg(1, sid, `history of ${sid}`)],
    }));
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: {
            listChatMessages,
            setUnauthorizedHandler: vi.fn(),
            getFleet: vi.fn(async () => ({ workers: [], tasks: [] })),
            getTaskEvents: vi.fn(async () => ({ events: [] })),
          },
        },
      ],
    });
    store = TestBed.inject(OrchestratorStore);
    socket = TestBed.inject(SyreSocketService);
  });

  afterEach(() => {
    socket.disconnect();
    restoreWs();
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  async function connectAndSelect(sid = 's1'): Promise<FakeWebSocket> {
    socket.connect();
    const ws = FakeWebSocket.last;
    ws.open();
    await store.selectSession(sid);
    return ws;
  }

  it('refuses to send while disconnected, keeps composer unlocked and reports an error', async () => {
    await store.selectSession('s1');
    const ok = socket.sendChatMessage('s1', 'hello');
    expect(ok).toBe(false);
    expect(store.sending()).toBe(false);
    expect(store.error()).toBe(CHAT_NOT_CONNECTED_ERROR);
    expect(store.messages().map((m) => m.content)).toEqual(['history of s1']);
  });

  it('sends over an open socket and unlocks on chat.done', async () => {
    const ws = await connectAndSelect();
    expect(socket.sendChatMessage('s1', 'hello')).toBe(true);
    expect(store.sending()).toBe(true);
    expect(ws.sentJSON().find((e) => e.type === 'chat.send')?.payload).toEqual({
      session_id: 's1',
      content: 'hello',
    });

    ws.receiveJSON('chat.delta', { session_id: 's1', delta: 'Hi' });
    expect(store.streamingBuffer()).toBe('Hi');

    ws.receiveJSON('chat.done', { session_id: 's1' });
    await vi.waitFor(() => expect(store.sending()).toBe(false));
    expect(store.streamingBuffer()).toBe('');
  });

  it('unlocks on chat.error and shows the error', async () => {
    const ws = await connectAndSelect();
    socket.sendChatMessage('s1', 'hello');
    ws.receiveJSON('chat.error', { session_id: 's1', error: 'model exploded' });
    expect(store.sending()).toBe(false);
    expect(store.error()).toBe('model exploded');
  });

  it('switching sessions mid-reply never leaves the new session locked', async () => {
    const ws = await connectAndSelect();
    socket.sendChatMessage('s1', 'hello');
    ws.receiveJSON('chat.delta', { session_id: 's1', delta: 'partial' });

    await store.selectSession('s2');
    expect(store.sending()).toBe(false);
    expect(store.streamingBuffer()).toBe('');

    // Reply for s1 finishing while s2 is active releases the in-flight marker.
    ws.receiveJSON('chat.done', { session_id: 's1' });
    await store.selectSession('s1');
    expect(store.sending()).toBe(false);
  });

  it('a dropped socket mid-reply unlocks the composer and refetches on reconnect', async () => {
    const ws = await connectAndSelect();
    socket.sendChatMessage('s1', 'hello');
    expect(store.sending()).toBe(true);

    ws.serverClose();
    expect(store.sending()).toBe(false);
    expect(store.error()).toBe(CHAT_CONNECTION_LOST_ERROR);

    listChatMessages.mockClear();
    await vi.advanceTimersByTimeAsync(1000);
    const ws2 = FakeWebSocket.last;
    expect(ws2).not.toBe(ws);
    ws2.open();
    await vi.waitFor(() => expect(listChatMessages).toHaveBeenCalledWith('s1'));
    await vi.waitFor(() => expect(store.error()).toBe(''));
  });

  it('rolls back the optimistic message when the socket write throws', async () => {
    const ws = await connectAndSelect();
    ws.send = () => {
      throw new Error('boom');
    };
    expect(socket.sendChatMessage('s1', 'hello')).toBe(false);
    expect(store.sending()).toBe(false);
    expect(store.messages().map((m) => m.content)).toEqual(['history of s1']);
  });

  it('ignores a stale listChatMessages response after switching sessions', async () => {
    let resolveSlow: (v: { messages: ChatMessage[] }) => void = () => undefined;
    listChatMessages.mockImplementationOnce(
      () => new Promise((resolve) => (resolveSlow = resolve)),
    );
    const slow = store.selectSession('slow');
    await store.selectSession('fast');
    resolveSlow({ messages: [msg(9, 'slow', 'stale')] });
    await slow;
    expect(store.activeSessionId()).toBe('fast');
    expect(store.messages().map((m) => m.content)).toEqual(['history of fast']);
  });
});

function session(id: string, overrides: Partial<ChatSession> = {}): ChatSession {
  return {
    id,
    sid: `c-${id}`,
    title: id,
    provider: '',
    model: '',
    created_at: '',
    updated_at: '',
    ...overrides,
  };
}

describe('OrchestratorStore init and draft persistence', () => {
  let listChatSessions: ReturnType<typeof vi.fn>;
  let listChatMessages: ReturnType<typeof vi.fn>;
  let deleteChatSession: ReturnType<typeof vi.fn>;
  let store: OrchestratorStore;

  beforeEach(() => {
    listChatSessions = vi.fn(async () => ({ sessions: [] as ChatSession[] }));
    listChatMessages = vi.fn(async () => ({ messages: [] as ChatMessage[] }));
    deleteChatSession = vi.fn(async (id: string) => ({ ok: true, id }));
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: {
            listChatSessions,
            listChatMessages,
            deleteChatSession,
            setUnauthorizedHandler: vi.fn(),
            getFleet: vi.fn(async () => ({ workers: [], tasks: [] })),
            getTaskEvents: vi.fn(async () => ({ events: [] })),
          },
        },
      ],
    });
    store = TestBed.inject(OrchestratorStore);
  });

  afterEach(() => {
    TestBed.resetTestingModule();
  });

  it('classifies orchestrator chats vs standalone agent chats', () => {
    expect(isOrchestratorChat(session('api'))).toBe(true);
    expect(isOrchestratorChat(session('exec', { backend: 'agent', agent: 'agy', fleet_tools: true }))).toBe(true);
    expect(isOrchestratorChat(session('tab', { backend: 'agent', agent: 'agy', fleet_tools: false }))).toBe(false);
    expect(isOrchestratorChat(session('tab2', { agent: 'codex' }))).toBe(false);
  });

  it('picks the first orchestrator chat on first load and never hijacks a standalone agent tab chat', async () => {
    const standalone = session('c-tab', { backend: 'agent', agent: 'agy', fleet_tools: false });
    const exec = session('c-exec', { backend: 'agent', agent: 'agy', fleet_tools: true });
    listChatSessions.mockResolvedValue({ sessions: [standalone, exec] });

    await store.init();
    expect(store.activeSessionId()).toBe('c-exec');
  });

  it('stays on New chat draft when only standalone agent chats exist', async () => {
    const standalone = session('c-tab', { backend: 'agent', agent: 'agy', fleet_tools: false });
    listChatSessions.mockResolvedValue({ sessions: [standalone] });

    await store.init();
    expect(store.activeSessionId()).toBe('');
  });

  it('preserves New chat (startDraft) when returning to Command view calls init() again', async () => {
    const exec = session('c-exec', { backend: 'agent', agent: 'agy', fleet_tools: true });
    listChatSessions.mockResolvedValue({ sessions: [exec] });

    await store.init();
    expect(store.activeSessionId()).toBe('c-exec');

    store.startDraft();
    expect(store.activeSessionId()).toBe('');

    // Simulate switching to Fleet and back to Command (ChatViewComponent ngOnInit -> orch.init()).
    await store.init();
    expect(store.activeSessionId()).toBe('');
  });

  it('preserves a user-selected older session when init() runs again', async () => {
    const s1 = session('c-1', { backend: 'agent', agent: 'agy', fleet_tools: true });
    const s2 = session('c-2', { backend: 'agent', agent: 'agy', fleet_tools: true });
    listChatSessions.mockResolvedValue({ sessions: [s1, s2] });

    await store.init();
    expect(store.activeSessionId()).toBe('c-1');

    await store.selectSession('c-2');
    await store.init();
    expect(store.activeSessionId()).toBe('c-2');
  });

  it('falls back to draft if the active session was deleted while away', async () => {
    const s1 = session('c-1', { backend: 'agent', agent: 'agy', fleet_tools: true });
    listChatSessions.mockResolvedValueOnce({ sessions: [s1] });

    await store.init();
    expect(store.activeSessionId()).toBe('c-1');

    listChatSessions.mockResolvedValueOnce({ sessions: [] });
    await store.init();
    expect(store.activeSessionId()).toBe('');
  });

  it('resets to a new chat draft when deleting with resetToDraft even if other chats exist or WS races ahead', async () => {
    const s1 = session('c-1', { backend: 'agent', agent: 'agy', fleet_tools: true });
    const s2 = session('c-2', { backend: 'agent', agent: 'agy', fleet_tools: true });
    listChatSessions.mockResolvedValue({ sessions: [s1, s2] });

    await store.init();
    expect(store.activeSessionId()).toBe('c-1');

    // Simulate the hub broadcasting chat_session_deleted before the HTTP DELETE resolves.
    deleteChatSession.mockImplementationOnce(async (id: string) => {
      await store.removeSession(id);
      return { ok: true, id };
    });

    await store.deleteSession('c-1', { resetToDraft: true });
    expect(deleteChatSession).toHaveBeenCalledWith('c-1');
    expect(store.sessions().map((s) => s.id)).toEqual(['c-2']);
    expect(store.activeSessionId()).toBe('');
  });
});
