import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FIXTURE_CHAT_ID, FIXTURE_WORKER_ID, claudeAccount, ev, resetSeq, sampleTurn } from '../../../testing/agent-chat.fixtures';
import { FakeWebSocket } from '../../../testing/fake-websocket';
import { AgentChatEvent } from '../models/agent-chat.models';
import { ChatSession } from '../models/syre.models';
import { ApiClientService } from '../services/api-client.service';
import { CHAT_PROTOCOL, ChatEventsQuery } from '../services/chat-protocol';
import { SyreSocketService } from '../services/syre-socket.service';
import { AgentAccountsStore } from './agent-accounts.store';
import { AgentChatStore } from './agent-chat.store';
import { CHAT_CHUNK, CHAT_HOT_EVENTS, CHAT_MAX_RESIDENT, ChatEventsPage } from './chat-window';
import { OrchestratorStore } from './orchestrator.store';

/** A page as the hub returns it; total defaults to everything up to this page. */
function page(events: AgentChatEvent[], offset = 0, total = offset + events.length): ChatEventsPage {
  return { events, offset, history: { first_seq: 1, last_seq: events[events.length - 1]?.seq ?? 0, total } };
}

/** A hub holding `log`, answering the events API's after_seq / before_seq / offset queries. */
function fakeHub(log: AgentChatEvent[]) {
  return async (_id: string, q: ChatEventsQuery): Promise<ChatEventsPage> => {
    const limit = q.limit ?? 1000;
    let evs: AgentChatEvent[];
    if (q.before !== undefined) {
      const older = log.filter((e) => !q.before || e.seq < q.before);
      evs = older.slice(Math.max(0, older.length - limit));
    } else if (q.offset !== undefined) {
      evs = log.slice(q.offset, q.offset + limit);
    } else {
      evs = log.filter((e) => e.seq > (q.after ?? 0)).slice(0, limit);
    }
    const offset = evs.length ? log.findIndex((e) => e.seq === evs[0].seq) : log.length;
    return { events: evs, offset, history: { first_seq: log[0]?.seq ?? 0, last_seq: log[log.length - 1]?.seq ?? 0, total: log.length } };
  };
}

/** n events of finished turns: user prompt, reply, turn end. */
function longChat(n: number): AgentChatEvent[] {
  resetSeq();
  const out: AgentChatEvent[] = [];
  for (let t = 0; out.length < n; t++) {
    const turn = `turn-${t}`;
    out.push(ev('user_message', { turn_id: turn, text: `question ${t}` }));
    out.push(ev('message', { turn_id: turn, message_id: `m${t}`, text: `answer ${t}` }));
    out.push(ev('turn_end', { turn_id: turn, stop_reason: 'end_turn' }));
  }
  return out.slice(0, n);
}

const chat: ChatSession = {
  id: FIXTURE_CHAT_ID,
  sid: 'sid-fixture',
  title: 'Tests',
  provider: '',
  model: 'sonnet',
  created_at: '',
  updated_at: '',
  backend: 'agent',
  worker_id: FIXTURE_WORKER_ID,
  agent: 'claude',
  account_id: 'claude',
};

describe('AgentChatStore', () => {
  let restoreWs: () => void;
  let pageAgentChatEvents: ReturnType<typeof vi.fn>;
  let searchAgentChatEvents: ReturnType<typeof vi.fn>;
  let store: AgentChatStore;
  let socket: SyreSocketService;

  beforeEach(() => {
    vi.useFakeTimers();
    resetSeq();
    restoreWs = FakeWebSocket.install();
    pageAgentChatEvents = vi.fn(async () => page([]));
    searchAgentChatEvents = vi.fn(async () => ({ matches: [], total: 0 }));
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: {
            pageAgentChatEvents,
            searchAgentChatEvents,
            setUnauthorizedHandler: vi.fn(),
            getFleet: vi.fn(async () => ({ workers: [], tasks: [] })),
            listAgentAccounts: vi.fn(async () => ({ accounts: [{ ...claudeAccount(), worker_id: FIXTURE_WORKER_ID }] })),
            patchAgentChat: vi.fn(async () => ({ ...chat, account_id: 'claude2' })),
          },
        },
      ],
    });
    store = TestBed.inject(AgentChatStore);
    socket = TestBed.inject(SyreSocketService);
    TestBed.inject(OrchestratorStore).sessions.set([chat]);
  });

  afterEach(() => {
    socket.disconnect();
    restoreWs();
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  function connect(): FakeWebSocket {
    socket.connect();
    const ws = FakeWebSocket.last;
    ws.open();
    return ws;
  }

  const frames = (ws: FakeWebSocket, type: string) => ws.sentJSON().filter((e) => e.type === type).map((e) => e.payload);

  it('applies agent.chat.event frames and updates the session status', () => {
    const ws = connect();
    for (const e of sampleTurn()) ws.receiveJSON(CHAT_PROTOCOL.wsEvent, e);
    const t = store.transcript(FIXTURE_CHAT_ID);
    expect(t.status).toBe('done');
    expect(t.items.map((i) => i.type)).toEqual(['user', 'thought', 'tool', 'plan', 'assistant', 'turn_end']);
    expect(TestBed.inject(OrchestratorStore).sessions()[0].status).toBe('done');
  });

  it('loads the log, then catches up after_seq on a gap and on reconnect', async () => {
    const events = sampleTurn();
    pageAgentChatEvents.mockResolvedValueOnce(page(events.slice(0, 5)));
    await store.open(FIXTURE_CHAT_ID);
    expect(pageAgentChatEvents).toHaveBeenLastCalledWith(FIXTURE_CHAT_ID, { before: 0, limit: CHAT_HOT_EVENTS });
    expect(store.transcript(FIXTURE_CHAT_ID).lastSeq).toBe(5);

    // seq 9 arrives while 6..8 were missed: fetch the gap instead of applying out of order.
    pageAgentChatEvents.mockResolvedValueOnce(page(events.slice(5, 9), 5));
    store.onEvent(events[8]);
    await vi.runAllTimersAsync();
    expect(pageAgentChatEvents).toHaveBeenLastCalledWith(FIXTURE_CHAT_ID, { after: 5, limit: 1000 });
    expect(store.transcript(FIXTURE_CHAT_ID).lastSeq).toBe(9);

    // Duplicates are ignored.
    store.onEvent(events[3]);
    expect(store.transcript(FIXTURE_CHAT_ID).lastSeq).toBe(9);

    TestBed.inject(OrchestratorStore).activeSessionId.set(FIXTURE_CHAT_ID);
    pageAgentChatEvents.mockResolvedValueOnce(page(events.slice(9), 9));
    await store.onReconnected();
    expect(pageAgentChatEvents).toHaveBeenLastCalledWith(FIXTURE_CHAT_ID, { after: 9, limit: 1000 });
    expect(store.transcript(FIXTURE_CHAT_ID).status).toBe('done');
  });

  describe('scrollback paging (SYR-HXACJ)', () => {
    const N = 4998; // whole turns
    let log: AgentChatEvent[];
    beforeEach(() => {
      log = longChat(N);
      pageAgentChatEvents.mockImplementation(fakeHub(log));
    });

    const textOf = () =>
      store
        .transcript(FIXTURE_CHAT_ID)
        .items.filter((i) => i.type === 'user')
        .map((i) => (i.type === 'user' ? i.text : ''));

    it('opens a long chat at its tail with the rest counted, not loaded', async () => {
      await store.open(FIXTURE_CHAT_ID);
      const p = store.pagingOf(FIXTURE_CHAT_ID);
      expect(p).toEqual({ before: N - CHAT_HOT_EVENTS, after: 0, resident: CHAT_HOT_EVENTS, loading: null });
      expect(store.transcript(FIXTURE_CHAT_ID).lastSeq).toBe(N);
      expect(store.transcript(FIXTURE_CHAT_ID).status).toBe('done');
    });

    it('pages older chunks in while scrolling up and evicts the newest, staying under budget', async () => {
      await store.open(FIXTURE_CHAT_ID);
      const pager = store.pager(FIXTURE_CHAT_ID);
      for (let i = 0; i < 60 && store.pagingOf(FIXTURE_CHAT_ID).before > 0; i++) {
        pager.setFocus(0);
        await pager.loadOlder();
        const p = store.pagingOf(FIXTURE_CHAT_ID);
        expect(p.resident).toBeLessThanOrEqual(CHAT_MAX_RESIDENT);
        expect(p.before + p.resident + p.after).toBe(N);
      }
      const p = store.pagingOf(FIXTURE_CHAT_ID);
      expect(p.before).toBe(0);
      expect(p.after).toBeGreaterThan(0);
      expect(textOf()[0]).toBe('question 0');

      // And back down: newer chunks page in, the oldest are evicted, and it reattaches.
      for (let i = 0; i < 60 && store.pagingOf(FIXTURE_CHAT_ID).after > 0; i++) {
        pager.setFocus(1);
        await pager.loadNewer();
        expect(store.pagingOf(FIXTURE_CHAT_ID).resident).toBeLessThanOrEqual(CHAT_MAX_RESIDENT);
      }
      expect(store.pagingOf(FIXTURE_CHAT_ID).after).toBe(0);
      expect(textOf().at(-1)).toBe(`question ${Math.floor((N - 1) / 3)}`);
    });

    it('evicts the oldest events as live events stream in at the tail', async () => {
      await store.open(FIXTURE_CHAT_ID);
      store.pager(FIXTURE_CHAT_ID).setFocus(1);
      resetSeq(N);
      for (let i = 0; i < 450; i++) {
        const e = ev('notice', { text: `live ${i}` });
        log.push(e);
        store.onEvent(e);
      }
      const p = store.pagingOf(FIXTURE_CHAT_ID);
      expect(p.resident).toBeLessThanOrEqual(CHAT_MAX_RESIDENT);
      expect(p.after).toBe(0);
      expect(p.before + p.resident).toBe(N + 450);
      const items = store.transcript(FIXTURE_CHAT_ID).items;
      expect(items.at(-1)).toMatchObject({ type: 'notice', text: 'live 449' });
    });

    it('while reading old history, live events update the status and count below without loading', async () => {
      await store.open(FIXTURE_CHAT_ID);
      await store.seek(FIXTURE_CHAT_ID, 0);
      const before = store.transcript(FIXTURE_CHAT_ID).items;
      const after0 = store.pagingOf(FIXTURE_CHAT_ID).after;
      resetSeq(N);
      const live = [ev('user_message', { turn_id: 'live', text: 'new prompt' }), ev('status', { turn_id: 'live', status: 'working' })];
      log.push(...live);
      for (const e of live) store.onEvent(e);
      expect(store.transcript(FIXTURE_CHAT_ID).items).toBe(before);
      expect(store.transcript(FIXTURE_CHAT_ID).status).toBe('working');
      expect(store.pagingOf(FIXTURE_CHAT_ID).after).toBe(after0 + 2);

      await store.jumpToEnd(FIXTURE_CHAT_ID);
      expect(store.pagingOf(FIXTURE_CHAT_ID).after).toBe(0);
      expect(textOf().at(-1)).toBe('new prompt');
    });

    it('seeks straight to a dragged-to position and to the first message', async () => {
      await store.open(FIXTURE_CHAT_ID);
      await store.seek(FIXTURE_CHAT_ID, 2500);
      let p = store.pagingOf(FIXTURE_CHAT_ID);
      expect(p.before).toBeLessThanOrEqual(2500);
      expect(p.before + p.resident).toBeGreaterThan(2500);
      expect(p.before + p.resident + p.after).toBe(N);
      expect(pageAgentChatEvents).toHaveBeenCalledTimes(2);

      await store.seek(FIXTURE_CHAT_ID, 0);
      p = store.pagingOf(FIXTURE_CHAT_ID);
      expect(p.before).toBe(0);
      expect(textOf()[0]).toBe('question 0');
    });

    it('drops a page that a seek made stale', async () => {
      await store.open(FIXTURE_CHAT_ID);
      const older = store.loadOlder(FIXTURE_CHAT_ID);
      const seek = store.seek(FIXTURE_CHAT_ID, 0);
      await Promise.all([older, seek]);
      const p = store.pagingOf(FIXTURE_CHAT_ID);
      expect(p.before).toBe(0);
      expect(p.resident).toBe(CHAT_HOT_EVENTS);
    });

    it('jumps back to the live tail when sending a prompt while paged out and deduplicates concurrent jumpToEnd calls', async () => {
      connect();
      await store.open(FIXTURE_CHAT_ID);
      await store.seek(FIXTURE_CHAT_ID, 0);
      expect(store.pagingOf(FIXTURE_CHAT_ID).after).toBeGreaterThan(0);

      pageAgentChatEvents.mockClear();
      expect(store.send(chat, 'jump me to the bottom')).toBe(true);
      // Calling jumpToEnd again right after send shares the in-flight tail fetch instead of duplicating it.
      await store.jumpToEnd(FIXTURE_CHAT_ID);

      expect(pageAgentChatEvents).toHaveBeenCalledTimes(1);
      expect(store.pagingOf(FIXTURE_CHAT_ID).after).toBe(0);
      const t = store.transcript(FIXTURE_CHAT_ID);
      expect(t.status).toBe('working');
      expect(t.items.at(-1)).toMatchObject({ type: 'user', text: 'jump me to the bottom', pending: true });
    });

    it('catches up to after === 0 when live events arrive while detached and race jumpToEnd', async () => {
      connect();
      await store.open(FIXTURE_CHAT_ID);
      await store.seek(FIXTURE_CHAT_ID, 0);
      expect(store.pagingOf(FIXTURE_CHAT_ID).after).toBeGreaterThan(0);

      // Simulate a live user_message arriving via WS while the initial tail page is in flight (before hub persisted it).
      const staleTail = await fakeHub(log)(FIXTURE_CHAT_ID, { before: 0, limit: CHAT_HOT_EVENTS });
      let resolveFirst!: (p: ChatEventsPage) => void;
      pageAgentChatEvents.mockImplementationOnce(
        () => new Promise<ChatEventsPage>((r) => {
          resolveFirst = r;
        }),
      );

      expect(store.send(chat, 'raced prompt')).toBe(true);
      const pendingTurnId = (store.transcript(FIXTURE_CHAT_ID).items.at(-1) as { turnId: string }).turnId;
      resetSeq(N);
      const echoed = ev('user_message', { turn_id: pendingTurnId, text: 'raced prompt' });
      log.push(echoed);
      store.onEvent(echoed);

      resolveFirst(staleTail);
      await store.jumpToEnd(FIXTURE_CHAT_ID);

      expect(store.pagingOf(FIXTURE_CHAT_ID).after).toBe(0);
      const users = store.transcript(FIXTURE_CHAT_ID).items.filter((i) => i.type === 'user');
      expect(users.filter((u) => u.text === 'raced prompt')).toHaveLength(1);
      expect(store.transcript(FIXTURE_CHAT_ID).status).toBe('working');
    });

    it('never evicts the older chunk just fetched even if focus is at the bottom', async () => {
      await store.open(FIXTURE_CHAT_ID);
      const pager = store.pager(FIXTURE_CHAT_ID);
      pager.setFocus(1);

      // Load older chunks repeatedly past CHAT_MAX_RESIDENT while focus remains at the bottom.
      const before0 = store.pagingOf(FIXTURE_CHAT_ID).before;
      await pager.loadOlder();
      await pager.loadOlder();
      await pager.loadOlder();

      // `before` must strictly decrease (trims from the bottom, never re-evicts the top).
      const afterLoad = store.pagingOf(FIXTURE_CHAT_ID);
      expect(afterLoad.before).toBe(before0 - 3 * CHAT_CHUNK);
      expect(afterLoad.after).toBeGreaterThan(0);
    });

    it('does not invalidate chatSummaries when paging refolds items without changing status or subtitle', async () => {
      await store.open(FIXTURE_CHAT_ID);
      const summaryBefore = store.chatSummaries();
      await store.pager(FIXTURE_CHAT_ID).loadOlder();
      expect(store.chatSummaries()).toBe(summaryBefore);
    });
  });

  it('sends chat.send with a turn id and an optimistic bubble; keeps the draft when offline', () => {
    expect(store.send(chat, 'hello')).toBe(false);
    expect(store.error()).toContain('Not connected');
    const ws = connect();
    expect(store.send(chat, 'hello', ['/var/tmp/a.png'])).toBe(true);
    const [payload] = frames(ws, CHAT_PROTOCOL.wsSend) as Array<Record<string, unknown>>;
    expect(payload).toMatchObject({ session_id: FIXTURE_CHAT_ID, content: 'hello', attachments: ['/var/tmp/a.png'] });
    expect(payload['turn_id']).toMatch(/^t-/);
    const t = store.transcript(FIXTURE_CHAT_ID);
    expect(t.status).toBe('working');
    expect(t.items[0]).toMatchObject({ type: 'user', pending: true, turnId: payload['turn_id'] });
  });

  it('responds to elicitations and controls the session with the protocol frames', () => {
    const ws = connect();
    ws.receiveJSON(
      CHAT_PROTOCOL.wsEvent,
      ev('elicitation', { elicitation: { id: 'el1', kind: 'permission', title: 'Run?', options: [{ id: 'allow_once', label: 'Allow once' }] } }),
    );
    expect(store.statusOf(FIXTURE_CHAT_ID)).toBe('awaiting_decision');
    store.respond(FIXTURE_CHAT_ID, 'el1', { optionId: 'allow_once', label: 'Allow once' });
    store.respond(FIXTURE_CHAT_ID, 'el1', { text: 'use main', label: 'use main' });
    expect(frames(ws, CHAT_PROTOCOL.wsRespond)).toEqual([
      // The hub keys these frames on session_id.
      { session_id: FIXTURE_CHAT_ID, elicitation_id: 'el1', option_id: 'allow_once' },
      { session_id: FIXTURE_CHAT_ID, elicitation_id: 'el1', text: 'use main' },
    ]);
    store.cancel(FIXTURE_CHAT_ID);
    store.control(FIXTURE_CHAT_ID, { model: 'opus', effort: 'high', approval_mode: '' });
    expect(frames(ws, CHAT_PROTOCOL.wsControl)).toEqual([
      { session_id: FIXTURE_CHAT_ID, cancel: true },
      { session_id: FIXTURE_CHAT_ID, model: 'opus', effort: 'high' },
    ]);
    expect(TestBed.inject(OrchestratorStore).sessions()[0]).toMatchObject({ model: 'opus', effort: 'high' });
  });

  it('retries the last user message', () => {
    const ws = connect();
    store.send(chat, 'first');
    ws.receiveJSON(CHAT_PROTOCOL.wsEvent, ev('error', { error: { kind: 'rate_limit', message: 'busy', retryable: true } }));
    expect(store.retry(chat)).toBe(true);
    expect((frames(ws, CHAT_PROTOCOL.wsSend) as Array<{ content: string }>).map((f) => f.content)).toEqual(['first', 'first']);
  });

  it('loads accounts on connect and applies fleet.update agent_accounts', async () => {
    const ws = connect();
    await vi.runAllTimersAsync();
    const accounts = TestBed.inject(AgentAccountsStore);
    expect(accounts.accounts().map((a) => a.id)).toEqual(['claude']);
    // The push carries the fleet's whole subscription list, which replaces the old one.
    ws.receiveJSON('fleet.update', {
      kind: CHAT_PROTOCOL.fleetAccountsKind,
      accounts: [
        { ...claudeAccount({ id: 'claude2', label: 'Claude 2', is_default: false }), worker_id: 'w2' },
        { ...claudeAccount(), worker_id: FIXTURE_WORKER_ID },
      ],
    });
    // Sorted: the agent's default first.
    expect(accounts.accounts().map((a) => a.label)).toEqual(['Claude', 'Claude 2']);
    expect(accounts.find('claude2')?.worker_id).toBe('w2');
  });

  describe('live chat list (fleet.update chat_session)', () => {
    const other: ChatSession = { ...chat, id: 'chat-other', title: 'From the CLI', status: 'working' };

    it('adds chats created elsewhere to the top and merges updates in place', () => {
      const ws = connect();
      const orch = TestBed.inject(OrchestratorStore);
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionKind, chat_session: other });
      expect(orch.sessions().map((s) => s.id)).toEqual(['chat-other', FIXTURE_CHAT_ID]);
      expect(store.statusOf('chat-other')).toBe('working');

      // A rename / settings change keeps the chat where it is.
      ws.receiveJSON('fleet.update', {
        kind: CHAT_PROTOCOL.fleetChatSessionKind,
        chat_session: { ...chat, title: 'Renamed', model: 'opus' },
      });
      expect(orch.sessions().map((s) => s.id)).toEqual(['chat-other', FIXTURE_CHAT_ID]);
      expect(orch.sessions()[1]).toMatchObject({ title: 'Renamed', model: 'opus' });
      // Malformed payloads are ignored.
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionKind });
      expect(orch.sessions()).toHaveLength(2);
    });

    it('updates the status of chats that are not open, even with a cached transcript', async () => {
      const ws = connect();
      const orch = TestBed.inject(OrchestratorStore);
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionKind, chat_session: other });
      await store.open('chat-other');
      orch.activeSessionId.set(FIXTURE_CHAT_ID);
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionKind, chat_session: { ...other, status: 'awaiting_decision' } });
      expect(store.statusOf('chat-other')).toBe('awaiting_decision');
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionKind, chat_session: { ...other, status: 'done' } });
      expect(store.statusOf('chat-other')).toBe('done');
    });

    it("leaves the open chat's status to its event stream", () => {
      const ws = connect();
      const orch = TestBed.inject(OrchestratorStore);
      orch.activeSessionId.set(FIXTURE_CHAT_ID);
      store.send(chat, 'hi');
      expect(store.statusOf(FIXTURE_CHAT_ID)).toBe('working');
      // A stale session broadcast must not flip the live pill back.
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionKind, chat_session: { ...chat, status: 'idle' } });
      expect(store.statusOf(FIXTURE_CHAT_ID)).toBe('working');
    });

    it('removes deleted chats and their transcript, selecting another when the open one goes', async () => {
      const ws = connect();
      const orch = TestBed.inject(OrchestratorStore);
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionKind, chat_session: other });
      await store.open('chat-other');
      orch.activeSessionId.set('chat-other');
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionDeletedKind, deleted_id: 'chat-other' });
      await vi.runAllTimersAsync();
      expect(orch.sessions().map((s) => s.id)).toEqual([FIXTURE_CHAT_ID]);
      expect(store.transcripts()['chat-other']).toBeUndefined();
      expect(orch.activeSessionId()).toBe(FIXTURE_CHAT_ID);

      // Unknown ids are ignored; deleting the last chat shows the new-chat draft.
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionDeletedKind, deleted_id: 'nope' });
      ws.receiveJSON('fleet.update', { kind: CHAT_PROTOCOL.fleetChatSessionDeletedKind, deleted_id: FIXTURE_CHAT_ID });
      await vi.runAllTimersAsync();
      expect(orch.sessions()).toEqual([]);
      expect(orch.activeSessionId()).toBe('');
    });
  });

  describe('chat search (SYR-FHWRV)', () => {
    it('delegates whole-conversation search to the hub and skips blank queries', async () => {
      searchAgentChatEvents.mockResolvedValue({
        matches: [{ seq: 4, offset: 3, kind: 'user_message', turn_id: 't1' }],
        total: 1,
      });
      const pager = store.pager(FIXTURE_CHAT_ID);
      expect(await pager.search('   ')).toEqual({ matches: [], total: 0 });
      expect(searchAgentChatEvents).not.toHaveBeenCalled();

      const res = await pager.search('needle');
      expect(searchAgentChatEvents).toHaveBeenCalledWith(FIXTURE_CHAT_ID, 'needle', false);
      expect(res.total).toBe(1);
      expect(res.matches[0].seq).toBe(4);

      await pager.search('needle', true);
      expect(searchAgentChatEvents).toHaveBeenCalledWith(FIXTURE_CHAT_ID, 'needle', true);
    });
  });

  describe('chat close (SYR-E2D56)', () => {
    it('sends chat.close over the socket without deleting the session', () => {
      socket.connect();
      const ws = FakeWebSocket.last!;
      ws.open();

      expect(store.close('')).toBe(false);
      expect(store.close(FIXTURE_CHAT_ID)).toBe(true);
      expect(frames(ws, CHAT_PROTOCOL.wsClose)).toEqual([
        { session_id: FIXTURE_CHAT_ID },
      ]);
    });
  });
});
