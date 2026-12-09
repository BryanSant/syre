import { describe, expect, it } from 'vitest';
import type { ChatSession, Task, Worker } from '../../core/models/syre.models';
import { buildWorkItems, countWorkerSlots, machineLoadLabel, occupiesSlot } from '../../core/state/work-logic';
import { machineBadge, queueReasons } from './fleet-logic';

function worker(over: Partial<Worker> = {}): Worker {
  return {
    id: 'w1',
    sid: 'mw1',
    name: 'Daybreak',
    host_group: 'Daybreak',
    os: 'windows',
    arch: 'amd64',
    isolation: 'host',
    permission_mode: 'full_access',
    agents: ['claude', 'agy'],
    tags: {},
    status: 'online',
    active_tasks: 0,
    last_seen_at: '2026-12-06T18:30:00Z',
    transport: 'outbound',
    drained: false,
    agents_use_git_bash: false,
    ...over,
  };
}

function task(id: string, over: Partial<Task> = {}): Task {
  return {
    id,
    sid: `t${id}`,
    worker_id: 'w1',
    project_id: 'p1',
    agent: 'agy',
    workdir: '/work',
    effective_dir: '/work',
    branch: 'main',
    mode: 'interactive',
    origin: 'external',
    permission_mode: 'full_access',
    orphan_policy: 'kill',
    status: 'idle',
    prompt: 'Work',
    summary: '',
    suspended_by: '',
    keep: false,
    created_at: '2026-12-06T18:00:00Z',
    ...over,
  };
}

function chat(id: string, over: Partial<ChatSession> = {}): ChatSession {
  return {
    id,
    sid: `c${id}`,
    title: 'Chat',
    backend: 'agent',
    provider: 'claude',
    model: 'opus',
    worker_id: 'w1',
    agent: 'claude',
    status: 'working',
    project_id: '',
    fleet_tools: false,
    suspended_by: '',
    keep: false,
    created_at: '2026-12-06T18:00:00Z',
    updated_at: '2026-12-06T18:10:00Z',
    ...over,
  };
}

describe('unified active counts and load-only badges', () => {
  it('counts running external sessions and sub-agent waits as live and active, while excluding idle external and Orchestrator chats', () => {
    const w = worker();
    const tasks: Task[] = [
      task('ext-run', { agent: 'claude', status: 'running' }),
      task('ext-idle', { agent: 'agy', status: 'idle' }),
      task('ext-sub', { agent: 'agy', status: 'idle' }),
    ];
    const chats: ChatSession[] = [
      chat('orchestrator', { fleet_tools: true, status: 'working' }),
      chat('direct-working', { fleet_tools: false, status: 'working' }),
      chat('direct-idle', { fleet_tools: false, status: 'idle' }),
    ];

    const items = buildWorkItems({
      tasks,
      chats,
      workers: { w1: w },
      projects: [],
      repos: [],
      questions: [],
      holds: [],
      interactive: () => false,
      reviewed: {},
      hasActiveAgents: (key) => key === 'task:ext-sub',
    });

    const byId = Object.fromEntries(items.map((it) => [it.id, it]));
    expect(byId['ext-run'].live).toBe(true);
    expect(byId['ext-run'].occupiesSlot).toBe(true);
    expect(byId['ext-idle'].live).toBe(false);
    expect(byId['ext-idle'].occupiesSlot).toBe(false);
    expect(byId['ext-sub'].live).toBe(true);
    expect(byId['ext-sub'].occupiesSlot).toBe(true);
    expect(byId['orchestrator'].occupiesSlot).toBe(false);
    expect(byId['direct-working'].occupiesSlot).toBe(true);
    expect(byId['direct-idle'].occupiesSlot).toBe(false);

    const counts = countWorkerSlots(tasks, items);
    expect(counts.get('w1')).toBe(3); // ext-run + ext-sub + direct-working
  });

  it('occupiesSlot treats active external tasks identically to managed tasks', () => {
    expect(occupiesSlot({ status: 'running', origin: 'external' })).toBe(true);
    expect(occupiesSlot({ status: 'waiting_input', origin: 'external' })).toBe(true);
    expect(occupiesSlot({ status: 'idle', origin: 'external' })).toBe(false);
  });

  it('never renders slot fractions or observed labels on machine load labels and badges', () => {
    const w = worker({ admission: { state: 'accepting' } });
    expect(machineBadge(w, 0)).toBe('IDLE');
    expect(machineBadge(w, 2)).toBe('OK');
    expect(machineBadge(worker({ admission: { state: 'holding', reason: 'RAM tight' } }), 2)).toBe('FULL');

    expect(machineLoadLabel(w, 2).text).toBe('Daybreak · 2 active');
    expect(machineLoadLabel(worker({ admission: { state: 'holding', reason: 'load high' } }), 2).text).toBe(
      'Daybreak · 2 active, holding',
    );
    expect(machineLoadLabel(worker({ admission: { state: 'full', reason: 'at configured throttle limit' } }), 2).text).toBe(
      'Daybreak · 2 active, throttled',
    );
  });

  it('queueReasons reports admission hold/throttle without synthetic slot fractions', () => {
    const w = worker({ admission: { state: 'holding', reason: 'holding: machine load 78% in hold band (cpu)' } });
    const queued = task('q1', { origin: 'orchestrator', status: 'queued', worker_id: 'w1', agent: 'claude' });
    const entries = queueReasons([queued], [w], (t) => t.prompt);
    expect(entries).toHaveLength(1);
    expect(entries[0].reasons[0].text).toBe('Daybreak: holding: machine load 78% in hold band (cpu)');
  });
});
