import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FakeWebSocket } from '../../testing/fake-websocket';
import { type AppContainer, createAppContainer } from '../app-context';
import {
  FRAME_HEADER_SIZE,
  FRAME_PTY_DATA,
  FRAME_PTY_SNAPSHOT,
  FRAME_PTY_STDIN,
} from '../models/syre.models';
import { AuthService } from './auth.service';
import {
  SyreSocketService,
} from './syre-socket.service';

describe('SyreSocketService', () => {
  let restoreWs: () => void;
  let api: Record<string, ReturnType<typeof vi.fn>>;
  let socket: SyreSocketService;
  let auth: AuthService;
  let app: AppContainer;

  beforeEach(async () => {
    vi.useFakeTimers();
    restoreWs = FakeWebSocket.install();
    api = {
      getMe: vi.fn(async () => ({ authenticated: true, auth_required: true, user: 'operator' })),
      getFleet: vi.fn(async () => ({ workers: [], tasks: [] })),
      listChatMessages: vi.fn(async () => ({ messages: [] })),
      getTaskEvents: vi.fn(async () => ({ events: [] })),
      listIssues: vi.fn(async () => ({ issues: [], edges: [], digests: [] })),
      listChatSessions: vi.fn(async () => ({ sessions: [] })),
      setUnauthorizedHandler: vi.fn(),
    };
    app = createAppContainer({ hostWindow: null });
    for (const [name, fn] of Object.entries(api)) {
      vi.spyOn(app.api as unknown as Record<string, () => unknown>, name).mockImplementation(fn as () => unknown);
    }
    auth = app.auth;
    await auth.checkAuth();
    api.getMe.mockClear();
    socket = app.socket;
  });

  afterEach(() => {
    socket.disconnect();
    restoreWs();
    vi.useRealTimers();
    app.dispose();
  });

  describe('PTY frames', () => {
    function frame(type: number, taskId: string, payload: string): ArrayBuffer {
      const enc = new TextEncoder();
      const id = enc.encode(taskId);
      const data = enc.encode(payload);
      const buf = new Uint8Array(FRAME_HEADER_SIZE + data.byteLength);
      buf[0] = type;
      buf.set(id, 1);
      buf.set(data, FRAME_HEADER_SIZE);
      return buf.buffer;
    }

    it('parses binary frames, strips NUL padding from the task id, and routes by task', () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      const a = vi.fn();
      const b = vi.fn();
      socket.subscribePty('task-a', a);
      socket.subscribePty('task-b', b);

      ws.receive(frame(FRAME_PTY_DATA, 'task-a', 'hello'));
      ws.receive(frame(FRAME_PTY_SNAPSHOT, 'task-b', 'screen'));
      ws.receive(frame(0x7f, 'task-a', 'ignored type'));
      ws.receive(new Uint8Array([FRAME_PTY_DATA, 1, 2]).buffer); // truncated header
      ws.receive(frame(FRAME_PTY_DATA, 'nobody', 'dropped'));

      expect(a).toHaveBeenCalledTimes(1);
      expect(a.mock.calls[0][0].taskId).toBe('task-a');
      expect(new TextDecoder().decode(a.mock.calls[0][0].data)).toBe('hello');
      expect(b.mock.calls[0][0].frameType).toBe(FRAME_PTY_SNAPSHOT);
    });

    it('reads a snapshot with line numbers as a snapshot that carries them (SYR-HXACJ)', () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      const a = vi.fn();
      socket.subscribePty('task-a', a);
      const payload = new Uint8Array(16 + 2);
      const view = new DataView(payload.buffer);
      view.setBigUint64(0, 99_000n);
      view.setBigUint64(8, 12n);
      payload.set(new TextEncoder().encode('$ '), 16);
      const buf = new Uint8Array(FRAME_HEADER_SIZE + payload.byteLength);
      buf[0] = 0x04;
      buf.set(new TextEncoder().encode('task-a'), 1);
      buf.set(payload, FRAME_HEADER_SIZE);
      ws.receive(buf.buffer);
      const ev = a.mock.calls[0][0];
      expect(ev.frameType).toBe(FRAME_PTY_SNAPSHOT);
      expect(ev.startLine).toBe(99_000);
      expect(ev.firstLine).toBe(12);
      expect(new TextDecoder().decode(ev.data)).toBe('$ ');
    });

    it('subscribes once per task, unsubscribes with the last listener, and resubscribes after reconnect', async () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      const off1 = socket.subscribePty('t1', vi.fn());
      const off2 = socket.subscribePty('t1', vi.fn());
      const pty = (w: FakeWebSocket) =>
        w
          .sentJSON()
          .filter((e) => e.type.startsWith('pty.'))
          .map((e) => [e.type, e.payload]);
      expect(pty(ws)).toEqual([['pty.subscribe', { task_id: 't1' }]]);

      ws.serverClose();
      await vi.advanceTimersByTimeAsync(1000);
      const ws2 = FakeWebSocket.last;
      ws2.open();
      expect(pty(ws2)).toEqual([['pty.subscribe', { task_id: 't1' }]]);

      off1();
      expect(pty(ws2)).toHaveLength(1);
      off2();
      expect(pty(ws2)).toEqual([
        ['pty.subscribe', { task_id: 't1' }],
        ['pty.unsubscribe', { task_id: 't1' }],
      ]);
    });

    it('reports presence when the socket opens (SYR-Z15J6)', () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      const presence = ws.sent.map((m) => (typeof m === 'string' ? JSON.parse(m) : null)).find((m) => m?.type === 'presence');
      expect(presence?.payload).toEqual({ visible: expect.any(Boolean), focused: expect.any(Boolean) });
    });

    it('encodes stdin as a binary frame', () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      socket.sendPtyStdin('t1', 'ls\r');
      const sent = new Uint8Array(ws.sent[ws.sent.length - 1] as ArrayBuffer); // after the presence report
      expect(sent[0]).toBe(FRAME_PTY_STDIN);
      expect(new TextDecoder().decode(sent.subarray(1, 3))).toBe('t1');
      expect(new TextDecoder().decode(sent.subarray(FRAME_HEADER_SIZE))).toBe('ls\r');
    });
  });

  describe('reconnect backoff', () => {
    it('backs off exponentially up to 15s and resets after a successful open', async () => {
      socket.connect();
      const delays: number[] = [];
      for (let i = 0; i < 6; i++) {
        const before = FakeWebSocket.instances.length;
        FakeWebSocket.last.serverClose();
        let waited = 0;
        while (FakeWebSocket.instances.length === before) {
          await vi.advanceTimersByTimeAsync(500);
          waited += 500;
        }
        delays.push(waited);
      }
      expect(delays).toEqual([1000, 2000, 4000, 8000, 15000, 15000]);

      FakeWebSocket.last.open();
      const before = FakeWebSocket.instances.length;
      FakeWebSocket.last.serverClose();
      await vi.advanceTimersByTimeAsync(1000);
      expect(FakeWebSocket.instances.length).toBe(before + 1);
    });

    it('re-reads chats and issues after a reconnect, not on the first connect (F3)', async () => {
      const listChatSessions = vi
        .spyOn(app.api, 'listChatSessions')
        .mockResolvedValue({ sessions: [{ id: 'c1', title: 'One', status: 'done', backend: 'agent' }] } as never);
      const listIssues = vi.spyOn(app.api, 'listIssues').mockResolvedValue({ issues: [], edges: [], digests: [] } as never);
      app.orchestrator.sessions.set([{ id: 'c1', title: 'One', status: 'working', backend: 'agent' } as never]);
      socket.connect();
      FakeWebSocket.last.open();
      expect(listChatSessions).not.toHaveBeenCalled();
      expect(listIssues).not.toHaveBeenCalled();
      FakeWebSocket.last.serverClose();
      await vi.advanceTimersByTimeAsync(1000);
      FakeWebSocket.last.open();
      await vi.advanceTimersByTimeAsync(0);
      flush();
      expect(listChatSessions).toHaveBeenCalledTimes(1);
      expect(listIssues).toHaveBeenCalledTimes(1);
      expect(app.orchestrator.sessions().find((x) => x.id === 'c1')?.status).toBe('done');
    });

    it('re-reads the devices after a reconnect, so a device paired or revoked while it was down shows', async () => {
      const listDevices = vi
        .spyOn(app.api, 'listDevices')
        .mockResolvedValue({ devices: [], current_device_id: '', idle_days: 90, auth_required: true } as never);
      socket.connect();
      FakeWebSocket.last.open();
      expect(listDevices).not.toHaveBeenCalled();
      FakeWebSocket.last.serverClose();
      await vi.advanceTimersByTimeAsync(1000);
      FakeWebSocket.last.open();
      await vi.advanceTimersByTimeAsync(0);
      expect(listDevices).toHaveBeenCalledTimes(1);
    });

    it('stops reconnecting after disconnect()', async () => {
      socket.connect();
      FakeWebSocket.last.open();
      socket.disconnect();
      const count = FakeWebSocket.instances.length;
      await vi.advanceTimersByTimeAsync(60000);
      expect(FakeWebSocket.instances.length).toBe(count);
    });
  });

  describe('fleet updates', () => {
    it('applies fleet.update frames to the stores and ignores malformed JSON', () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      const fleet = app.fleet;
      ws.receive('{not json');
      ws.receiveJSON('fleet.update', {
        kind: 'worker',
        worker: { id: 'w1', name: 'box', host_group: 'box', status: 'online' },
      });
      ws.receiveJSON('fleet.update', { kind: 'worker_deleted', deleted_id: 'nope' });
      flush();
      expect(fleet.workersById()['w1']?.name).toBe('box');
      ws.receiveJSON('fleet.update', { kind: 'worker_deleted', deleted_id: 'w1' });
      flush();
      expect(fleet.workersById()['w1']).toBeUndefined();
    });

    it('applies deploy, environment and incident frames to the Ship view\'s stores', () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      const deploys = app.deploys;
      const incidents = app.incidents;
      ws.receiveJSON('fleet.update', {
        kind: 'environment',
        environment: { id: 'e1', sid: 'en1abcd', project_id: 'p1', name: 'staging', kind: 'staging', requires_approval: false, position: 0, targets: [], secret_sets: [], created_at: '', updated_at: '' },
      });
      ws.receiveJSON('fleet.update', {
        kind: 'deploy',
        deploy: { id: 'd1', sid: 'dp1abcd', project_id: 'p1', release_id: 'r1', environment_id: 'e1', state: 'applying', trigger: 'release', requester: 'syre', created_at: '2026-12-06T10:00:00Z', updated_at: '', project: 'Factory', environment: 'staging', environment_kind: 'staging', release_sid: 'rl1abcd', commits: [], services: [], targets: [] },
      });
      const inc = { id: 'n1', sid: 'nc1abcd', fingerprint: 'f', project_id: 'p1', environment_id: 'e1', environment: 'staging', service: 'api', kind: 'health', state: 'open', count: 1, opens: 1, interval_ms: 30000, first_seen: '', last_seen: '', opened_at: '2026-12-06T10:05:00Z', updated_at: '' };
      ws.receiveJSON('fleet.update', { kind: 'incident', incident: inc });
      flush();
      expect(deploys.environmentsFor('p1').map((e) => e.name)).toEqual(['staging']);
      flush();
      expect(deploys.deploysFor('p1', 10).map((d) => d.state)).toEqual(['applying']);
      flush();
      expect(incidents.openFor('p1').map((i) => i.sid)).toEqual(['nc1abcd']);
      ws.receiveJSON('fleet.update', { kind: 'incident', incident: { ...inc, state: 'resolved' } });
      flush();
      expect(incidents.openFor('p1')).toEqual([]);
    });

    it('forwards fleet.update audit entries to AuditStore subscribers', () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      const seen: number[] = [];
      const unsubscribe = app.audit.subscribe((ev) => seen.push(ev.id));
      ws.receiveJSON('fleet.update', {
        kind: 'audit',
        audit: { id: 7, created_at: '2026-11-22T00:00:00Z', user: 'mcp', action: 'task.cancel', task_id: 't1' },
      });
      ws.receiveJSON('fleet.update', { kind: 'audit' });
      unsubscribe();
      ws.receiveJSON('fleet.update', { kind: 'audit', audit: { id: 8, created_at: '', user: 'x', action: 'y' } });
      expect(seen).toEqual([7]);
    });

    it('applies issue, edge, and issue_deleted frames', () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      const issues = app.issues;
      ws.receiveJSON('fleet.update', {
        kind: 'issue',
        issue: {
          id: 'a',
          sid: 'ta',
          project_id: 'p',
          kind: 'feature',
          title: 'Schema',
          acceptance: [],
          labels: [],
          priority: 'P2',
          status: 'ready',
          created_at: '',
          updated_at: '',
        },
      });
      flush();
      expect(issues.bySid('ta')?.title).toBe('Schema');
      ws.receiveJSON('fleet.update', {
        kind: 'issue_edge',
        issue_edge: { issue_id: 'b', blocked_by_id: 'a', created_at: '' },
      });
      flush();
      expect(issues.edges()).toEqual([{ issue_id: 'b', blocked_by_id: 'a', created_at: '' }]);
      ws.receiveJSON('fleet.update', {
        kind: 'issue_edge_deleted',
        issue_edge: { issue_id: 'b', blocked_by_id: 'a' },
      });
      flush();
      expect(issues.edges()).toEqual([]);
      issues.upsertEdge({ issue_id: 'b', blocked_by_id: 'a', created_at: '' });
      ws.receiveJSON('fleet.update', {
        kind: 'issue_edge_deleted',
        issue_edge: { issue_id: 'b', blocked_by_id: 'a' },
      });
      flush();
      expect(issues.edges()).toEqual([]);
      ws.receiveJSON('fleet.update', { kind: 'issue_deleted', deleted_id: 'a' });
      flush();
      expect(issues.bySid('ta')).toBeUndefined();
    });
  });

  describe('chat subscriptions', () => {
    function chatFrames(ws: FakeWebSocket) {
      return ws.sentJSON().filter((e) => e.type.startsWith('chat.'));
    }

    it('subscribes to the active session, switches on select, and resubscribes after reconnect', async () => {
      const orch = app.orchestrator;
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();

      orch.activeSessionId.set('s1');
      flush();
      expect(chatFrames(ws)).toEqual([
        { type: 'chat.subscribe', ts: expect.any(String), payload: { session_id: 's1' } },
      ]);

      orch.activeSessionId.set('s2');
      flush();
      expect(
        chatFrames(ws)
          .slice(1)
          .map((e) => [e.type, e.payload]),
      ).toEqual([
        ['chat.unsubscribe', { session_id: 's1' }],
        ['chat.subscribe', { session_id: 's2' }],
      ]);

      ws.serverClose();
      await vi.advanceTimersByTimeAsync(1000);
      const ws2 = FakeWebSocket.last;
      ws2.open();
      expect(chatFrames(ws2).map((e) => [e.type, e.payload])).toEqual([
        ['chat.subscribe', { session_id: 's2' }],
      ]);
    });

    it('defers the subscribe until the socket opens', () => {
      const orch = app.orchestrator;
      orch.activeSessionId.set('s1');
      flush();
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();
      expect(chatFrames(ws).map((e) => [e.type, e.payload])).toEqual([
        ['chat.subscribe', { session_id: 's1' }],
      ]);
    });
  });

  describe('session expiry', () => {
    async function failHandshakes(n: number): Promise<void> {
      for (let i = 0; i < n; i++) {
        FakeWebSocket.last.serverClose();
        await vi.advanceTimersByTimeAsync(16000);
      }
    }

    it('re-checks /api/auth/me after a failed handshake and stops when the session is gone', async () => {
      socket.connect();
      api['getMe'].mockResolvedValueOnce({ authenticated: false, auth_required: true, user: '' });
      FakeWebSocket.last.serverClose();
      await vi.waitFor(() => expect(api['getMe']).toHaveBeenCalledTimes(1));
      await vi.waitFor(() => expect(auth.authenticated()).toBe(false));

      const count = FakeWebSocket.instances.length;
      await vi.advanceTimersByTimeAsync(60000);
      expect(FakeWebSocket.instances.length).toBe(count);
      expect(socket.state()).toBe('disconnected');
    });

    it('keeps retrying when the session is still valid', async () => {
      socket.connect();
      await failHandshakes(2);
      expect(api['getMe']).toHaveBeenCalledTimes(2);
      expect(auth.authenticated()).toBe(true);
      const ws = FakeWebSocket.last;
      ws.open();
      flush();
      expect(socket.state()).toBe('connected');
    });

    it('does not check the session when a socket that opened closes', async () => {
      socket.connect();
      for (let i = 0; i < 3; i++) {
        FakeWebSocket.last.open();
        FakeWebSocket.last.serverClose();
        await vi.advanceTimersByTimeAsync(16000);
      }
      expect(api['getMe']).not.toHaveBeenCalled();
    });
  });

  describe('agent login (SYR-0SQ9T)', () => {
    it('sends agent.login.start/code/cancel and dispatches agent.login.event frames', () => {
      socket.connect();
      const ws = FakeWebSocket.last;
      ws.open();

      const seen: unknown[] = [];
      const unsub = socket.onAgentLoginEvent((ev) => seen.push(ev));

      expect(socket.startAgentLogin({ login_id: 'l1', worker_id: 'w1', account_id: 'codex' })).toBe(true);
      expect(socket.submitAgentLoginCode({ login_id: 'l1', worker_id: 'w1', account_id: 'codex', code: 'XYZ-123' })).toBe(true);
      expect(socket.cancelAgentLogin({ login_id: 'l1', worker_id: 'w1', account_id: 'codex' })).toBe(true);

      const sent = ws
        .sentJSON()
        .filter((e) => e.type.startsWith('agent.login.'))
        .map((e) => [e.type, e.payload]);
      expect(sent).toEqual([
        ['agent.login.start', { login_id: 'l1', worker_id: 'w1', account_id: 'codex' }],
        ['agent.login.code', { login_id: 'l1', worker_id: 'w1', account_id: 'codex', code: 'XYZ-123' }],
        ['agent.login.cancel', { login_id: 'l1', worker_id: 'w1', account_id: 'codex' }],
      ]);

      ws.receiveJSON('agent.login.event', {
        login_id: 'l1',
        account_id: 'codex',
        kind: 'user_code',
        user_code: 'ABCD-1234',
        at: '2026-11-29T00:00:00Z',
      });
      expect(seen).toHaveLength(1);
      expect(seen[0]).toMatchObject({ login_id: 'l1', kind: 'user_code', user_code: 'ABCD-1234' });

      unsub();
      ws.receiveJSON('agent.login.event', {
        login_id: 'l1',
        account_id: 'codex',
        kind: 'done',
        at: '2026-11-29T00:00:01Z',
      });
      expect(seen).toHaveLength(1);
    });
  });
});
