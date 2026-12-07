import { describe, expect, it } from 'vitest';
import { Hold } from '../models/control.models';
import { ChatSession, Task, Worker } from '../models/syre.models';
import { QuestionView } from '../models/question.models';
import { WorkInputs, buildWorkItems, chatOccupiesSlot, countWorkerSlots, groupByProject, machineLoadLabel, observedClientLabel, occupiesSlot } from './work-logic';

const NOW = Date.parse('2026-11-23T15:00:00');

const worker = (over: Partial<Worker> = {}): Worker =>
  ({
    id: 'w1',
    sid: 'mw1',
    name: 'desk',
    host_group: '',
    os: 'linux',
    arch: 'amd64',
    isolation: 'host',
    permission_mode: 'full_access',
    agents: [],
    tags: {},
    status: 'online',
    last_seen_at: new Date(NOW).toISOString(),
    ...over,
  }) as Worker;

const task = (id: string, status: Task['status'], over: Partial<Task> = {}): Task =>
  ({
    id,
    sid: `t${id}`,
    worker_id: 'w1',
    agent: 'claude',
    status,
    prompt: `Do ${id}\n- first\n- second`,
    workdir: '/src/web',
    effective_dir: '',
    origin: 'orchestrator',
    created_at: new Date(NOW - 3600_000).toISOString(),
    started_at: new Date(NOW - 3000_000).toISOString(),
    ...over,
  }) as Task;

const chat = (id: string, status: string, over: Partial<ChatSession> = {}): ChatSession =>
  ({ id, sid: `c${id}`, title: `Chat ${id}`, provider: '', model: '', created_at: '', updated_at: new Date(NOW).toISOString(), backend: 'agent', agent: 'codex', worker_id: 'w1', status, ...over }) as ChatSession;

const question = (id: string, over: Partial<QuestionView> = {}): QuestionView =>
  ({
    id,
    sid: `q${id}`,
    chat_id: 'c1',
    kind: 'question',
    source: 'ask_user',
    prompt: `Question ${id}?`,
    allow_text: true,
    status: 'open',
    blocked_since: new Date(NOW - 60_000).toISOString(),
    ask_count: 1,
    created_at: new Date(NOW - 60_000).toISOString(),
    updated_at: new Date(NOW - 60_000).toISOString(),
    messages: [],
    options: [{ id: 'o1', label: 'Yes' }, { id: 'o2', label: 'No' }],
    ...over,
  }) as QuestionView;

function inputs(over: Partial<WorkInputs> = {}): WorkInputs {
  return {
    tasks: [],
    chats: [],
    workers: { w1: worker() },
    projects: [],
    repos: [],
    questions: [],
    holds: [],
    interactive: () => false,
    reviewed: {},
    now: NOW,
    ...over,
  };
}

describe('work items (work-logic)', () => {
  it('puts tasks and agent chats in board columns with a control annunciator', () => {
    const items = buildWorkItems(
      inputs({
        tasks: [
          task('q', 'queued'),
          task('r', 'running'),
          task('w', 'waiting_input'),
          task('s', 'suspended'),
          task('h', 'running'),
          task('d', 'completed', { completed_at: new Date(NOW - 600_000).toISOString() }),
          task('v', 'completed', { completed_at: new Date(NOW - 600_000).toISOString(), git_summary_json: JSON.stringify({ dirty_files: ['?? a.go'] }) }),
          task('x', 'canceled', { completed_at: new Date(NOW - 60_000).toISOString() }),
          task('o', 'idle', { origin: 'external' }),
          task('scratch', 'running', { origin: 'scratch' }),
        ],
        chats: [chat('c1', 'working'), chat('c2', 'awaiting_decision'), chat('orch', 'working', { fleet_tools: true })],
        holds: [{ id: 'h1', sid: 'h1', scope_kind: 'session', task_id: 'h' } as Hold],
      }),
    );
    const by = Object.fromEntries(items.map((i) => [i.id, i]));
    expect(by['scratch']).toBeUndefined();
    expect(by['orch']).toMatchObject({ kind: 'chat', column: 'running', origin: 'orchestrator', live: true });
    expect(by['q']).toMatchObject({ column: 'queued', control: 'QUEUED', live: true });
    expect(by['r']).toMatchObject({ column: 'running', control: 'ORCH', title: 'Do r', goal: 'Do r' });
    expect(by['w']).toMatchObject({ column: 'awaiting_decision', control: 'ASKING' });
    expect(by['s']).toMatchObject({ column: 'running', control: 'SUSPENDED' });
    expect(by['h']).toMatchObject({ control: 'HELD' });
    expect(by['d']).toMatchObject({ column: 'done', control: 'DONE', live: false });
    expect(by['v']).toMatchObject({ column: 'review', hasChanges: true });
    expect(by['x']).toMatchObject({ column: 'done', control: 'STOPPED' });
    expect(by['o']).toMatchObject({ observed: true, live: false, column: null });
    expect(by['c1']).toMatchObject({ kind: 'chat', column: 'running', sessionKind: 'chat' });
    expect(by['c2']).toMatchObject({ column: 'awaiting_decision', control: 'ASKING' });
  });

  it('marks YOU for Take Control, STALE when the machine stops reporting, and counts questions', () => {
    const items = buildWorkItems(
      inputs({
        tasks: [task('a', 'running'), task('b', 'running', { worker_id: 'w2' })],
        workers: { w1: worker(), w2: worker({ id: 'w2', name: 'mac', status: 'offline' }) },
        interactive: (id) => id === 'a',
        questions: [question('1', { task_id: 'a' })],
      }),
    );
    expect(items.find((i) => i.id === 'a')).toMatchObject({ control: 'YOU', questions: 1, column: 'awaiting_decision' });
    expect(items.find((i) => i.id === 'b')).toMatchObject({ control: 'STALE', stale: true, machine: 'mac' });
  });

  it('an approved review moves to Done today', () => {
    const t = task('v', 'completed', { completed_at: new Date(NOW - 60_000).toISOString(), git_summary_json: JSON.stringify({ commits: ['abc fix'] }) });
    expect(buildWorkItems(inputs({ tasks: [t] }))[0].column).toBe('review');
    expect(buildWorkItems(inputs({ tasks: [t], reviewed: { v: 'approved' } }))[0].column).toBe('done');
  });

  it('groups queue work by project, attention first', () => {
    const projects = [
      { id: 'p-web', sid: 'pweb', name: 'web', is_default: false, created_at: '' },
      { id: 'p-api', sid: 'papi', name: 'api', is_default: false, created_at: '' },
    ];
    const items = buildWorkItems(
      inputs({
        projects,
        tasks: [
          task('a', 'running', { project_id: 'p-web' }),
          task('b', 'waiting_input', { project_id: 'p-web' }),
          task('c', 'running', { project_id: 'p-api', workdir: '/src/api' }),
        ],
      }),
    );
    const groups = groupByProject(items.filter((i) => i.live));
    expect(groups.map((g) => g.name)).toEqual(['web', 'api']);
    expect(groups[0].items.map((i) => i.id)).toEqual(['b', 'a']);
  });

  it('never generates synthetic lanes and resolves tasks/chats to real projects or Ad-hoc', () => {
    const projects = [
      { id: '00000000-0000-0000-0000-000000000001', sid: 'pdef', name: 'Ad-hoc', is_default: true, created_at: '' },
      { id: 'p-syre', sid: 'psyre', name: 'Syre', is_default: false, created_at: '' },
      { id: 'p-web', sid: 'pweb', name: 'Website', is_default: false, created_at: '' },
    ];
    const repos = [
      { id: 'r-syre', sid: 'rsyre', project_ids: ['p-syre'], name: 'syre', identity: 'remote' as const, remote_url: 'https://github.com/org/syre.git', created_at: '' },
    ];
    const workers = {
      w1: worker({
        facts: {
          cpu_cores: 8,
          ram_total_mb: 16384,
          swap_total_mb: 0,
          swap_used_mb: 0,
          disk_total_gb: 500,
          disk_free_gb: 200,
          tmp_is_tmpfs: false,
          is_wsl: false,
          is_container: false,
          is_mac_container: false,
          is_vm: false,
          checkouts: [{ path: '/Users/bryan/src/syre', remote_url: 'git@github.com:org/syre.git', branch: 'main' }],
        },
      }),
    };
    const items = buildWorkItems(
      inputs({
        projects,
        repos,
        workers,
        tasks: [
          task('t-explicit', 'running', { project_id: 'p-web', workdir: '/Users/bryan/src/syre' }),
          task('t-repo', 'running', { project_id: '', repo_id: 'r-syre', workdir: '/tmp/other' }),
          task('t-path', 'running', { project_id: '', workdir: '/Users/bryan/src/syre/web' }),
          task('t-loose-dir', 'running', { project_id: '', workdir: '/Users/bryan' }),
          task('t-empty', 'running', { project_id: '', workdir: '' }),
        ],
        chats: [
          chat('c-explicit', 'working', { project_id: 'p-web', cwd: '/Users/bryan' }),
          chat('c-path', 'working', { cwd: '/Users/bryan/src/syre' }),
          chat('c-loose-dir', 'working', { cwd: '/Users/bryan' }),
          chat('c-empty', 'working', { cwd: '' }),
        ],
      }),
    );
    const by = Object.fromEntries(items.map((i) => [i.id, i]));
    expect(by['t-explicit']).toMatchObject({ projectKey: 'p:p-web', projectName: 'Website' });
    expect(by['t-repo']).toMatchObject({ projectKey: 'p:p-syre', projectName: 'Syre' });
    expect(by['t-path']).toMatchObject({ projectKey: 'p:p-syre', projectName: 'Syre' });
    expect(by['t-loose-dir']).toMatchObject({ projectKey: 'p:00000000-0000-0000-0000-000000000001', projectName: 'Ad-hoc' });
    expect(by['t-empty']).toMatchObject({ projectKey: 'p:00000000-0000-0000-0000-000000000001', projectName: 'Ad-hoc' });
    expect(by['c-explicit']).toMatchObject({ projectKey: 'p:p-web', projectName: 'Website' });
    expect(by['c-path']).toMatchObject({ projectKey: 'p:p-syre', projectName: 'Syre' });
    expect(by['c-loose-dir']).toMatchObject({ projectKey: 'p:00000000-0000-0000-0000-000000000001', projectName: 'Ad-hoc' });
    expect(by['c-empty']).toMatchObject({ projectKey: 'p:00000000-0000-0000-0000-000000000001', projectName: 'Ad-hoc' });
    for (const it of items) {
      expect(it.projectKey.startsWith('p:')).toBe(true);
      expect(['bryan', 'Chats', 'No project', 'syre']).not.toContain(it.projectName);
    }
  });

  it('labels machine load for the fleet strip and ignores observed sessions for slots', () => {
    expect(machineLoadLabel(worker(), 0)).toEqual({ text: 'desk', note: '', tone: 'muted' });
    expect(machineLoadLabel(worker(), 1)).toEqual({ text: 'desk · 1 active', note: '1 active', tone: 'muted' });
    // No fixed slots: the static max_concurrent (2 here) never makes a machine look full.
    expect(machineLoadLabel(worker(), 2)).toEqual({ text: 'desk · 2 active', note: '2 active', tone: 'muted' });
    expect(machineLoadLabel(worker({ admission: { state: 'accepting', effective_max: 4 } }), 3).text).toBe('desk · 3 active');
    // A machine that isn't admitting says why, from its admission state.
    expect(machineLoadLabel(worker({ admission: { state: 'full', reason: 'at concurrency ceiling (4/4)', effective_max: 4 } }), 4)).toEqual({
      text: 'desk · 4 active, at ceiling',
      note: '4 active, at ceiling',
      tone: 'warn',
      reason: 'at concurrency ceiling (4/4)',
    });
    expect(machineLoadLabel(worker({ admission: { state: 'pacing', reason: 'pacing launches for warmup (40s left)' } }), 1)).toMatchObject({ text: 'desk · 1 active, pacing', tone: 'warn' });
    expect(machineLoadLabel(worker({ admission: { state: 'paused', reason: 'Syre Share is set to 0% (paused)' } }), 0)).toMatchObject({ text: 'desk · paused', tone: 'muted' });
    expect(machineLoadLabel(worker({ drained: true, admission: { state: 'full' } }), 2)).toEqual({ text: 'desk · 2 active, draining', note: '2 active, draining', tone: 'muted' });
    expect(
      machineLoadLabel(
        worker({
          metrics: {
            cpu_percent: 25,
            mem_used_mb: 8000,
            mem_total_mb: 16000,
            loadavg: 0,
            load: {
              at: '2026-12-06T23:40:00Z',
              agent_cpu_percent: 100,
              other_cpu_percent: 50,
              agent_rss_mb: 1024,
              other_rss_mb: 4096,
              sessions: [
                { external_id: 'ext-1', cpu_percent: 80, rss_mb: 600, peak_rss_mb: 600, procs: 2 },
                { external_id: 'ext-2', cpu_percent: 20, rss_mb: 400, peak_rss_mb: 400, procs: 1 },
              ],
            },
          },
        }),
        0,
      ),
    ).toEqual({ text: 'desk · 2 observed', note: '2 observed', tone: 'muted' });
    expect(machineLoadLabel(worker({ status: 'offline', last_seen_at: new Date(Date.now() - 240_000).toISOString() }), 0)).toMatchObject({ text: 'desk offline 4m', note: 'offline 4m', tone: 'stale' });
    expect(occupiesSlot({ status: 'running', origin: 'orchestrator' })).toBe(true);
    expect(occupiesSlot({ status: 'idle', origin: 'external' })).toBe(false);
    // The session behind a chat the user started on an issue holds no slot, between turns
    // or during one: its turns count through the chat.
    expect(occupiesSlot({ status: 'idle', origin: 'direct', mode: 'chat' })).toBe(false);
    expect(occupiesSlot({ status: 'running', origin: 'direct', mode: 'chat' })).toBe(false);
    expect(occupiesSlot({ status: 'running', origin: 'direct', mode: 'interactive' })).toBe(true);
  });

  it('excludes idle/done/failed/cancelled/suspended chats with open questions from machine slot counts while keeping Decisions visibility', () => {
    for (const s of ['starting', 'working', 'awaiting_decision']) {
      expect(chatOccupiesSlot(s)).toBe(true);
    }
    for (const s of ['idle', 'done', 'failed', 'cancelled', 'suspended', 'released']) {
      expect(chatOccupiesSlot(s)).toBe(false);
    }

    const ghostChats = [
      chat('g1', 'idle'),
      chat('g2', 'done'),
      chat('g3', 'failed'),
      chat('g4', 'cancelled'),
      chat('g5', 'suspended'),
      chat('g6', 'idle'),
    ];
    const ghostQuestions = ghostChats.map((c, idx) => question(`gq${idx}`, { chat_id: c.id }));
    const ghostItems = buildWorkItems(inputs({ chats: ghostChats, questions: ghostQuestions }));

    // Every historical chat with an open question stays visible in Decisions,
    // but none of them occupies a machine concurrency slot.
    for (const it of ghostItems) {
      expect(it.questions).toBe(1);
      expect(it.column).toBe('awaiting_decision');
      expect(it.occupiesSlot).toBe(false);
    }
    expect(ghostItems.find((i) => i.id === 'g1')?.control).toBe('ASKING');
    expect(ghostItems.find((i) => i.id === 'g2')?.control).toBe('ASKING');

    const emptySlots = countWorkerSlots([], ghostItems);
    expect(emptySlots.get('w1') ?? 0).toBe(0);
    expect(machineLoadLabel(worker(), emptySlots.get('w1') ?? 0).text).toBe('desk');

    // Actively starting, working, or in-process awaiting_decision chats DO occupy slots.
    const activeItems = buildWorkItems(
      inputs({
        chats: [...ghostChats, chat('a1', 'working'), chat('a2', 'awaiting_decision'), chat('a3', 'starting')],
        questions: ghostQuestions,
      }),
    );
    expect(activeItems.find((i) => i.id === 'a1')?.occupiesSlot).toBe(true);
    expect(activeItems.find((i) => i.id === 'a2')?.occupiesSlot).toBe(true);
    expect(activeItems.find((i) => i.id === 'a3')?.occupiesSlot).toBe(true);
    const activeSlots = countWorkerSlots([], activeItems);
    expect(activeSlots.get('w1')).toBe(3);
  });

  it('names the app an observed session was started in', () => {
    expect(observedClientLabel('vscode-agent-host')).toBe('VS Code');
    expect(observedClientLabel('github/cli')).toBe('Copilot CLI');
    expect(observedClientLabel('github/acp')).toBe('an ACP client');
    expect(observedClientLabel('konsert')).toBe('konsert');
    expect(observedClientLabel('')).toBeUndefined();
    expect(observedClientLabel(undefined)).toBeUndefined();
    const items = buildWorkItems(
      inputs({ tasks: [task('o', 'running', { origin: 'external', client: 'vscode-agent-host' }), task('r', 'running', { client: 'vscode-agent-host' })] }),
    );
    const by = Object.fromEntries(items.map((i) => [i.id, i]));
    expect(by['o'].observedClient).toBe('VS Code');
    expect(by['r'].observedClient).toBeUndefined(); // only observed sessions carry it
  });

  it('orders task title and GOAL as title -> prompt -> issue -> project name, never agent name', () => {
    const items = buildWorkItems(
      inputs({
        tasks: [
          task('obs-titled', 'running', { origin: 'external', agent: 'claude', prompt: '', title: 'Run the demo unit tests' }),
          task('obs-prompt', 'running', { origin: 'external', agent: 'copilot', prompt: 'Fix the flaky test\nmore details', title: '' }),
          task('obs-issue', 'running', { origin: 'external', agent: 'grok', prompt: '', title: '', issue_title: 'Add dark mode' }),
          task('obs-bare', 'running', { origin: 'external', agent: 'claude', prompt: '', title: '', workdir: '/src/syre' }),
          task('obs-done', 'completed', { origin: 'external', agent: 'claude', prompt: '', title: 'Fix login', summary: '' }),
          task('obs-done-sum', 'completed', { origin: 'external', agent: 'claude', prompt: '', title: 'Fix login', summary: 'All 42 tests pass' }),
        ],
      }),
    );
    const by = Object.fromEntries(items.map((i) => [i.id, i]));
    expect(by['obs-titled']).toMatchObject({ title: 'Run the demo unit tests', goal: 'Run the demo unit tests' });
    expect(by['obs-prompt']).toMatchObject({ title: 'Fix the flaky test', goal: 'Fix the flaky test' });
    expect(by['obs-issue']).toMatchObject({ title: 'Add dark mode', goal: 'Add dark mode' });
    expect(by['obs-bare']).toMatchObject({ title: 'New session', goal: 'New session', untitled: true });
    expect(by['obs-bare'].title).not.toContain('claude');
    expect(by['obs-bare'].goal).not.toContain('claude');
    expect(by['obs-done']).toMatchObject({ title: 'Fix login', goal: 'Fix login', now: 'Finished' });
    expect(by['obs-done-sum']).toMatchObject({ title: 'Fix login', goal: 'Fix login', now: 'All 42 tests pass' });
  });
});
