import { createEffect, createRoot, flush, snapshot } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FIXTURE_CHAT_ID, ev, resetSeq } from '../../testing/agent-chat.fixtures';
import { createAppContainer, type AppContainer } from '../app-context';
import { AGENT_EVENT, type AgentChatEvent } from '../models/agent-chat.models';
import type { ChatSession } from '../models/syre.models';
import type { ApiClientService } from '../services/api-client.service';
import type { ChatTransportService } from '../services/chat-transport.service';
import { AgentChatStore } from './agent-chat.store';
import type { ChatEventsPage } from './chat-window';
import { OrchestratorStore } from './orchestrator.store';
import { applyEvents, emptyTranscript } from './chat-transcript';

function page(events: AgentChatEvent[], total = events.length): ChatEventsPage {
  return {
    events,
    offset: Math.max(0, total - events.length),
    history: { first_seq: events[0]?.seq ?? 0, last_seq: events.at(-1)?.seq ?? 0, total },
  };
}

describe('AgentChatStore (Solid 2.0 fine-grained streaming)', () => {
  it('isolates message_delta streaming updates so sibling chats do not re-evaluate', () => {
    const app = createAppContainer({ hostWindow: null });
    const now = new Date().toISOString();

    app.agentChat.onEvent({
      chat_id: 'chat-a',
      turn_id: 'turn-1',
      seq: 1,
      kind: AGENT_EVENT.messageDelta,
      at: now,
      text: 'Hello',
    });
    app.agentChat.onEvent({
      chat_id: 'chat-b',
      turn_id: 'turn-1',
      seq: 1,
      kind: AGENT_EVENT.messageDelta,
      at: now,
      text: 'Sibling',
    });
    flush();

    let runsA = 0;
    let runsB = 0;
    let lastA = '';
    let lastB = '';

    const dispose = createRoot((d) => {
      createEffect(
        () => {
          const items = app.agentChat.transcripts()['chat-a']?.items;
          const last = items?.[items.length - 1];
          return last && last.type === 'assistant' ? last.text : '';
        },
        (val) => {
          runsA++;
          lastA = val;
        },
      );

      createEffect(
        () => {
          const items = app.agentChat.transcripts()['chat-b']?.items;
          const last = items?.[items.length - 1];
          return last && last.type === 'assistant' ? last.text : '';
        },
        (val) => {
          runsB++;
          lastB = val;
        },
      );

      return d;
    });

    flush();
    expect(runsA).toBe(1);
    expect(runsB).toBe(1);
    expect(lastA).toBe('Hello');
    expect(lastB).toBe('Sibling');

    for (let i = 0; i < 20; i++) {
      app.agentChat.onEvent({
        chat_id: 'chat-a',
        turn_id: 'turn-1',
        seq: i + 2,
        kind: AGENT_EVENT.messageDelta,
        at: now,
        text: ` ${i}`,
      });
      flush();
    }

    expect(lastA).toContain('Hello 0 1');
    expect(runsA).toBe(21);
    // Sibling chat subscriber NEVER re-ran across 20 streaming token deltas!
    expect(runsB).toBe(1);
    expect(lastB).toBe('Sibling');

    dispose();
    app.dispose();
  });
});

describe('AgentChatStore catch-up and the streaming fast path', () => {
  let app: AppContainer;
  beforeEach(() => {
    resetSeq();
    app = createAppContainer({ hostWindow: null });
  });
  afterEach(() => app.dispose());

  it('holds live events that arrive during a catch-up and applies them after it (F1)', async () => {
    const all = [
      ev('user_message', { text: 'go' }),
      ev('status', { status: 'working' }),
      ev('message_delta', { text: 'a' }),
      ev('message_delta', { text: 'b' }),
      ev('message_delta', { text: 'c' }),
      ev('turn_end', { stop_reason: 'end_turn' }),
    ];
    const [e1, e2, e3, e4, e5, e6] = all;
    let release!: (p: ChatEventsPage) => void;
    const spy = vi
      .spyOn(app.api, 'pageAgentChatEvents')
      .mockResolvedValueOnce(page([e1]))
      .mockImplementationOnce(() => new Promise((r) => (release = r)));

    await app.agentChat.open(FIXTURE_CHAT_ID);
    // e2 was missed; e3 shows the gap and starts a catch-up.
    app.agentChat.onEvent(e3);
    // These land while the fetch is in flight.
    app.agentChat.onEvent(e4);
    app.agentChat.onEvent(e5);
    app.agentChat.onEvent(e6);
    release(page([e2, e3], 3));
    await app.agentChat.catchUp(FIXTURE_CHAT_ID);
    flush();

    expect(spy).toHaveBeenCalledTimes(2);
    const t = app.agentChat.transcript(FIXTURE_CHAT_ID);
    expect(t.lastSeq).toBe(6);
    expect(t.status).toBe('done');
    const reply = t.items.find((i) => i.type === 'assistant');
    expect(reply && reply.type === 'assistant' && reply.text).toBe('abc');
  });

  it('keeps held events when the catch-up fails, and the next catch-up applies them', async () => {
    const [e1, e2, e3, e4] = [
      ev('user_message', { text: 'go' }),
      ev('message_delta', { text: 'a' }),
      ev('message_delta', { text: 'b' }),
      ev('turn_end', { stop_reason: 'end_turn' }),
    ];
    vi.spyOn(app.api, 'pageAgentChatEvents')
      .mockResolvedValueOnce(page([e1]))
      .mockRejectedValueOnce(new Error('offline'))
      .mockResolvedValueOnce(page([e2, e3, e4]));
    await app.agentChat.open(FIXTURE_CHAT_ID);
    app.agentChat.onEvent(e4);
    await app.agentChat.catchUp(FIXTURE_CHAT_ID).catch(() => undefined);
    expect(app.agentChat.transcript(FIXTURE_CHAT_ID).lastSeq).toBe(1);
    await app.agentChat.catchUp(FIXTURE_CHAT_ID);
    flush();
    const t = app.agentChat.transcript(FIXTURE_CHAT_ID);
    expect(t.lastSeq).toBe(4);
    expect(t.status).toBe('done');
  });

  it('streams deltas live into exactly what a refold of the same events gives (F5)', async () => {
    const events = [
      ev('user_message', { text: 'go' }),
      ev('thought_delta', { text: 'hmm ' }),
      ev('thought_delta', { text: 'ok' }),
      ev('message_delta', { text: 'Hel' }),
      ev('message_delta', { text: 'lo' }),
      ev('message_delta', { message_id: 'm2', text: 'Two' }),
    ];
    vi.spyOn(app.api, 'pageAgentChatEvents').mockResolvedValueOnce(page(events.slice(0, 1)));
    await app.agentChat.open(FIXTURE_CHAT_ID);
    for (const e of events.slice(1)) app.agentChat.onEvent(e);
    flush();

    const live = snapshot(app.agentChat.transcript(FIXTURE_CHAT_ID).items);
    const folded = applyEvents(emptyTranscript(FIXTURE_CHAT_ID), events).items;
    expect(live).toEqual(folded);
    const thought = live.find((i) => i.type === 'thought');
    expect(thought && thought.type === 'thought' && thought.endedAt).toBe(events[2].at);
    const reply = live.find((i) => i.type === 'assistant');
    expect(reply && reply.type === 'assistant' && reply.endedAt).toBe(events[4].at);
  });

  it("keeps each chat's error to that chat, so one Wall tile's failure is not shown under every tile (F8)", () => {
    const chat = { id: 'chat-a', title: 'A', backend: 'agent' } as ChatSession;
    // The socket is not open, so the send fails.
    expect(app.agentChat.send(chat, 'hello')).toBe(false);
    flush();
    expect(app.agentChat.errorOf('chat-a')).toContain('Not connected');
    expect(app.agentChat.errorOf('chat-b')).toBe('');
    app.agentChat.setError('chat-a', '');
    flush();
    expect(app.agentChat.errorOf('chat-a')).toBe('');
  });
});

describe('AgentChatStore.createForDraft', () => {
  it('reuses the chat a failed first send created instead of creating a second one', async () => {
    let n = 0;
    const api = {
      createAgentChat: vi.fn(async () => ({ id: `chat-${++n}`, status: 'ready' }) as ChatSession),
    } as unknown as ApiClientService;
    let open = false;
    const transport = {
      get isOpen() {
        return open;
      },
      send: () => open,
    } as unknown as ChatTransportService;
    const store = new AgentChatStore(api, transport, new OrchestratorStore(api));
    const req = { title: 'first', agent: 'claude', account_id: 'claude', cwd: '~' };

    const first = await store.createForDraft(req);
    flush();
    expect(store.send(first, 'hello')).toBe(false);
    const retry = await store.createForDraft({ ...req, title: 'first again' });
    expect(retry.id).toBe(first.id);
    expect(api.createAgentChat).toHaveBeenCalledTimes(1);

    open = true;
    expect(store.send(retry, 'hello')).toBe(true);
    // Once its first message went out the chat is no draft's any more.
    const next = await store.createForDraft(req);
    expect(next.id).not.toBe(first.id);
    // A draft for another account gets its own chat.
    open = false;
    const other = await store.createForDraft({ ...req, account_id: 'claude2' });
    expect(other.id).not.toBe(next.id);
  });
});

describe('AgentChatStore.applyControls', () => {
  function setup() {
    const api = {
      patchAgentChat: vi.fn(async (id: string, patch: Record<string, unknown>) => ({ id, ...patch }) as unknown as ChatSession),
    } as unknown as ApiClientService;
    const transport = { control: vi.fn(() => true) } as unknown as ChatTransportService;
    return { api, transport, store: new AgentChatStore(api, transport, new OrchestratorStore(api)) };
  }

  it("sends another account and the composer's model in one request, never a separate control the hub could undo", async () => {
    const { api, transport, store } = setup();
    await store.applyControls(
      { id: 'c1', account_id: 'mock2' },
      { account_id: 'mock', model: 'mock-mini', effort: '', approval_mode: 'auto' },
    );
    expect(api.patchAgentChat).toHaveBeenCalledExactlyOnceWith('c1', {
      account_id: 'mock',
      model: 'mock-mini',
      approval_mode: 'auto',
    });
    expect(transport.control).not.toHaveBeenCalled();
  });

  it('sends the same account as a control only', async () => {
    const { api, transport, store } = setup();
    await store.applyControls({ id: 'c1', account_id: 'mock' }, { account_id: 'mock', model: 'mock-fast' });
    expect(api.patchAgentChat).not.toHaveBeenCalled();
    expect(transport.control).toHaveBeenCalledExactlyOnceWith({ session_id: 'c1', model: 'mock-fast' });
  });
});
