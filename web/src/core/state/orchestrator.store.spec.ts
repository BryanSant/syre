import { flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import type { ChatSession } from '../models/syre.models';
import type { ApiClientService } from '../services/api-client.service';
import { OrchestratorStore } from './orchestrator.store';

const chat = (id: string, status = 'working'): ChatSession => ({ id, title: id, status, backend: 'agent' }) as ChatSession;

describe('OrchestratorStore.refreshSessions', () => {
  it('takes the hub list, keeping sessions added, changed or removed while it was in flight (F3)', async () => {
    let release!: (v: { sessions: ChatSession[] }) => void;
    const api = { listChatSessions: () => new Promise((r) => (release = r)) } as unknown as ApiClientService;
    const orch = new OrchestratorStore(api);
    orch.sessions.set([chat('slept'), chat('deleted-away'), chat('pushed'), chat('removed-now')]);
    const pending = orch.refreshSessions();
    orch.sessions.update((l) => l.map((s) => (s.id === 'pushed' ? chat('pushed', 'awaiting_decision') : s)));
    orch.sessions.update((l) => [...l.filter((s) => s.id !== 'removed-now'), chat('created-now')]);
    release({ sessions: [chat('slept', 'done'), chat('pushed', 'working'), chat('removed-now')] });
    await pending;
    flush();
    expect(orch.sessions().map((s) => [s.id, s.status])).toEqual([
      ['slept', 'done'],
      ['pushed', 'awaiting_decision'],
      ['created-now', 'working'],
    ]);
  });
});
