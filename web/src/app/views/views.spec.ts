import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter, Router, UrlSegment } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { viewMatcher, VIEWS } from '../app.routes';
import { Hold, OverrideRequest, Veto, formatDuration } from '../core/models/control.models';
import { ChatSession, PolicyProposal, Task, Worker } from '../core/models/syre.models';
import { QuestionView } from '../core/models/question.models';
import { ApiClientService } from '../core/services/api-client.service';
import { HOST_WINDOW, SyreHostInfo } from '../core/services/host.service';
import { ControlStore } from '../core/state/control.store';
import { FleetStore } from '../core/state/fleet.store';
import { DecisionsStore, nextPendingKey, overrideScope, overrideTitle, vetoDetails, vetoEscalated } from '../core/state/decisions.store';
import { OrchestratorStore } from '../core/state/orchestrator.store';
import { QuestionsStore } from '../core/state/questions.store';
import { WorkInputs, buildWorkItems, chatOccupiesSlot, countWorkerSlots, groupByProject, machineLoadLabel, observedClientLabel, occupiesSlot } from '../core/state/work-logic';
import { WorkStore } from '../core/state/work.store';
import { HoldsRequestsComponent } from '../features/control/holds-requests.component';
import { DecisionsDialogComponent } from '../features/decisions/decisions-dialog.component';
import { DecisionItemComponent } from '../features/decisions/decision-item.component';
import { ariaShortcut, isApplePlatform, shortcutLabel } from '../layout/hotkey.service';
import { viewForKey, ViewShellComponent, panelForKey } from './view-shell.component';
import { ViewUiStore } from './view-ui.store';
import { pageCount, pageOf, tilesPerPage, ObserveStore } from './observe/observe.store';
import { suggestTiles } from './observe/observe-view.component';
import { receiptsFor } from './plan/review-logic';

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

/** Lets chained promise continuations (store -> API mock -> component) run. */
async function flushMicrotasks(): Promise<void> {
  for (let i = 0; i < 20; i++) await Promise.resolve();
}

const veto = (id: string, over: Partial<Veto> = {}): Veto => ({
  id,
  sid: `v${id}`,
  reason: 'wrong_machine',
  note: 'use CI',
  summary: `The user vetoed task t${id} (claude on desk: "x") — reason: wrong machine`,
  task_id: id,
  fleet_event_id: 1,
  created_at: new Date(Date.now() - 60_000).toISOString(),
  status: 'sent',
  ack_deadline: new Date(Date.now() + 9 * 60_000).toISOString(),
  ...over,
});

const override = (id: string, over: Partial<OverrideRequest> = {}): OverrideRequest => ({
  id,
  sid: `o${id}`,
  chat_id: 'c-orch',
  scope_kind: 'policy',
  worker_id: 'w1',
  rules: ['max_sessions'],
  duration_seconds: 1800,
  reason: 'The e2e suite must run next to the build',
  consequences: 'For 30m, desk may take work its machine policy rules out (max_sessions).',
  status: 'pending',
  created_at: new Date(Date.now() - 30_000).toISOString(),
  use_count: 0,
  ...over,
});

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

describe('decisions queue', () => {
  it('walks to the next pending item after the current one, wrapping, or none', () => {
    expect(nextPendingKey(['a', 'b', 'c'], ['a', 'b', 'c'], 'a')).toBe('b');
    expect(nextPendingKey(['a', 'b', 'c'], ['a', 'c'], 'c')).toBe('a');
    expect(nextPendingKey(['a', 'b'], ['b', 'z'], 'b')).toBe('z');
    expect(nextPendingKey(['a'], ['a'], 'a')).toBeNull();
  });

  it('reads a veto\'s reason and knows when it went unacknowledged past its deadline', () => {
    expect(vetoDetails(veto('a'))).toEqual({ reason: 'Wrong machine', note: 'use CI' });
    expect(vetoEscalated(veto('a'))).toBe(false);
    expect(vetoEscalated(veto('a'), Date.now() + 10 * 60_000)).toBe(true);
    expect(vetoEscalated(veto('a', { escalated_at: new Date().toISOString() }))).toBe(true);
    expect(vetoEscalated(veto('a', { acked_at: new Date().toISOString() }), Date.now() + 3600_000)).toBe(false);
  });

  it('describes override requests: title, scope and duration', () => {
    expect(formatDuration(1800)).toBe('30m');
    expect(formatDuration(5400)).toBe('1h30m');
    expect(formatDuration(7200)).toBe('2h');
    expect(overrideTitle(override('a'), 'mac')).toBe('Suspend max_sessions on mac for 30m');
    expect(overrideTitle(override('a', { rules: ['quiet_hours', 'max_sessions'], duration_seconds: 3600 }), 'mac')).toBe('Suspend quiet_hours, max_sessions on mac for 1h');
    const hold = { id: 'h1', sid: 'h1', scope_kind: 'machine', summary: 'The user stopped everything on mac', cause: { actor: 'user', confidence: 'certain' }, created_at: '' };
    expect(overrideTitle(override('b', { scope_kind: 'hold', hold_id: 'h1' }), 'mac', hold)).toBe('Lift hold H1 on mac for 30m');
    expect(overrideScope(override('b', { scope_kind: 'hold', hold_id: 'h1' }), 'mac', hold)).toBe('Hold H1 on mac: The user stopped everything on mac');
    expect(overrideScope(override('a'), 'mac')).toBe('mac: suspend max_sessions');
    expect(overrideScope(override('c', { scope_kind: 'machine' }), 'mac')).toBe('Every machine and resource hold on mac');
  });

  describe('DecisionsStore and the dialog', () => {
    let api: Record<string, ReturnType<typeof vi.fn>>;
    beforeEach(() => {
      localStorage.clear();
      vi.useFakeTimers();
      api = {
        setUnauthorizedHandler: vi.fn(),
        listQuestions: vi.fn(async () => ({ questions: [] })),
        answerQuestion: vi.fn(async (id: string) => question(id, { status: 'answered', answer: { by: { actor: 'user' }, at: '' } as QuestionView['answer'] })),
        resolveRequest: vi.fn(async (id: string, status: string) => ({ id, status })),
        decideOverride: vi.fn(async (id: string, decision: string) => override(id, { status: decision === 'approve' ? 'approved' : 'denied' })),
        dismissVeto: vi.fn(async (id: string) => veto(id, { dismissed_at: new Date().toISOString(), status: 'dismissed' })),
      };
      TestBed.configureTestingModule({ providers: [{ provide: ApiClientService, useValue: api }] });
    });
    afterEach(() => {
      vi.useRealTimers();
      TestBed.resetTestingModule();
    });

    it('lists vetoes, questions, requests and reviews as entries; answering advances, the last one says All caught up', async () => {
      const store = TestBed.inject(DecisionsStore);
      const questions = TestBed.inject(QuestionsStore);
      const control = TestBed.inject(ControlStore);
      questions.apply(question('a', { impact: 'high' }));
      control.applyRequest({ id: 'r1', sid: 'rq1', worker_id: 'w1', description: 'Restart nginx', status: 'open', created_at: new Date().toISOString() });
      expect(store.entries().map((e) => e.key)).toEqual(['q:a', 'r:r1']);
      expect(store.count()).toBe(2);

      store.open('q:a');
      expect(store.isOpen()).toBe(true);
      expect(store.current()?.key).toBe('q:a');
      expect(store.position()).toEqual({ index: 0, total: 2 });

      await questions.answer(questions.question('a')!, { option_id: 'o1' });
      store.advance('q:a');
      vi.advanceTimersByTime(1300);
      expect(store.current()?.key).toBe('r:r1');

      await control.resolveRequest(control.requests()[0], 'done');
      store.advance('r:r1');
      vi.advanceTimersByTime(1300);
      expect(store.caughtUp()).toBe(true);
      vi.advanceTimersByTime(2000);
      expect(store.isOpen()).toBe(false);
    });

    it('orders open requests alongside questions by blocking impact, snooze state and age', () => {
      const store = TestBed.inject(DecisionsStore);
      const questions = TestBed.inject(QuestionsStore);
      const control = TestBed.inject(ControlStore);
      const now = Date.now();
      store.now.set(now);
      questions.now.set(now);

      // Blocking question (3 blocks) -> orchestrator request (blast radius 2) -> older request (0, 20m) -> regular question (0, 5m) -> newer request (0, 1m) -> snoozed high-impact question.
      questions.apply(question('q-hi', { blocks: ['i1', 'i2', 'i3'], blocked_since: new Date(now - 2 * 60_000).toISOString() }));
      questions.apply(question('q-reg', { blocked_since: new Date(now - 5 * 60_000).toISOString() }));
      questions.apply(question('q-snoozed', { impact: 'high', blocks: ['i1', 'i2', 'i3', 'i4'], snoozed_until: new Date(now + 60 * 60_000).toISOString(), blocked_since: new Date(now - 30 * 60_000).toISOString() }));
      control.applyRequest({ id: 'r-new', sid: 'rqnew', worker_id: 'w1', description: 'Newer request', status: 'open', impact: 1, created_at: new Date(now - 60_000).toISOString() });
      control.applyRequest({ id: 'r-old', sid: 'rqold', worker_id: 'w1', description: 'Older request', status: 'open', impact: 1, created_at: new Date(now - 20 * 60_000).toISOString() });
      control.applyRequest({ id: 'r-cmd', sid: 'rqcmd', worker_id: 'w1', description: 'Orchestrator request', status: 'open', orchestrator: true, impact: 3, created_at: new Date(now - 3 * 60_000).toISOString() });

      expect(store.entries().map((e) => e.key)).toEqual([
        'q:q-hi',
        'r:r-cmd',
        'r:r-old',
        'q:q-reg',
        'r:r-new',
        'q:q-snoozed',
      ]);
      const cmdEntry = store.entries().find((e) => e.key === 'r:r-cmd')!;
      expect(cmdEntry.impact).toBe(3);
      expect(cmdEntry.meta).toContain('orchestrator');
      expect(cmdEntry.meta).toContain('blocked 3m');
    });

    it('resolving a request in the queue shows its blocking impact and resolves it in the holds-and-requests panel too', async () => {
      const store = TestBed.inject(DecisionsStore);
      const control = TestBed.inject(ControlStore);
      TestBed.inject(FleetStore).upsertWorker(worker());
      const req = {
        id: 'r1',
        sid: 'rq1',
        worker_id: 'w1',
        machine_name: 'desk',
        chat_sid: 'c1',
        chat_title: 'Deploy nginx',
        orchestrator: true,
        impact: 3,
        resource: { kind: 'service', name: 'nginx' },
        description: 'Restart nginx with sudo',
        status: 'open',
        created_at: new Date(Date.now() - 8 * 60_000).toISOString(),
      };
      control.applyRequest(req);

      const panelFixture = TestBed.createComponent(HoldsRequestsComponent);
      panelFixture.detectChanges();
      expect((panelFixture.nativeElement as HTMLElement).querySelectorAll('[data-request="rq1"]')).toHaveLength(1);

      store.open('r:r1');
      const dialogFixture = TestBed.createComponent(DecisionsDialogComponent);
      dialogFixture.detectChanges();
      const dialogRoot = dialogFixture.nativeElement as HTMLElement;
      const card = dialogRoot.querySelector('[data-testid="decision-request"]')!;
      expect(card.getAttribute('data-impact')).toBe('3');
      expect(card.querySelector('[data-testid="request-impact"]')?.textContent).toContain('Blocking the orchestrator');
      expect(card.querySelector('[data-testid="request-impact"]')?.textContent).toContain('service nginx');
      expect(card.querySelector('[data-testid="request-blocked"]')?.textContent).toContain('blocked 8m');

      card.querySelector<HTMLButtonElement>('[data-testid="request-decline-rq1"]')!.click();
      await flushMicrotasks();
      expect(api['resolveRequest']).toHaveBeenCalledWith('r1', 'declined', undefined);

      // Shared ControlStore state removes it from both the queue and the holds-and-requests panel.
      expect(control.requests()).toEqual([]);
      expect(store.entries()).toEqual([]);
      panelFixture.detectChanges();
      expect((panelFixture.nativeElement as HTMLElement).querySelectorAll('[data-request="rq1"]')).toHaveLength(0);
      dialogFixture.detectChanges();
      expect(dialogRoot.querySelector('[data-testid="request-resolved"]')?.textContent).toContain('Declined: the agent was told.');

      // Live websocket update resolving another request removes it from the queue too.
      control.applyRequest({ ...req, id: 'r2', sid: 'rq2' });
      expect(store.entries().map((e) => e.key)).toEqual(['r:r2']);
      control.applyRequest({ ...req, id: 'r2', sid: 'rq2', status: 'done' });
      expect(store.entries()).toEqual([]);

      dialogFixture.destroy();
      panelFixture.destroy();
    });

    it('orders vetoes and override requests; a veto resolves itself once acknowledged', () => {
      const store = TestBed.inject(DecisionsStore);
      const control = TestBed.inject(ControlStore);
      TestBed.inject(FleetStore).upsertWorker(worker());
      TestBed.inject(QuestionsStore).apply(question('a'));
      control.applyVeto(veto('waiting', { status: 'delivered', delivered_at: new Date().toISOString(), delivered_to: 'the orchestrator (chat co)' }));
      control.applyVeto(veto('late', { escalated_at: new Date().toISOString(), status: 'escalated' }));
      control.applyOverride(override('o1'));
      expect(store.entries().map((e) => e.key)).toEqual(['v:late', 'q:a', 'o:o1', 'v:waiting']);
      const [late, , ov, waiting] = store.entries();
      expect(late.tag).toBe('P1');
      expect(late.meta).toContain('not acknowledged');
      expect(waiting.tag).toBe('P3');
      expect(waiting.meta).toContain('waiting for the agent');
      expect(ov).toMatchObject({ kind: 'override', tag: 'P2', sid: 'oo1', title: 'Suspend max_sessions on desk for 30m' });
      expect(ov.meta).toContain('orchestrator');

      // The agent acknowledges on its next turn: the hub's update removes it.
      control.applyVeto(veto('waiting', { acked_at: new Date().toISOString(), status: 'acknowledged' }));
      expect(store.entries().map((e) => e.key)).toEqual(['v:late', 'q:a', 'o:o1']);
      // A decided override leaves too.
      control.applyOverride(override('o1', { status: 'approved' }));
      expect(store.entries().map((e) => e.key)).toEqual(['v:late', 'q:a']);
    });

    it('a shells reminder is one Decisions item per session with Kill all, Ask agent and Keep running', async () => {
      const store = TestBed.inject(DecisionsStore);
      const control = TestBed.inject(ControlStore);
      TestBed.inject(FleetStore).upsertWorker(worker());
      api['keepShells'] = vi.fn(async () => ({ ok: true }));
      api['shellAction'] = vi.fn(async () => ({ ok: true, shells: 2 }));
      const reminder = {
        id: 'task:t1', task_id: 't1', worker_id: 'w1', title: '2 shells left running by Fix login', session_title: 'Fix login', shells: 2,
        shell_list: [{ id: 'pid:41', kind: 'shell' as const, state: 'idle' as const, pid: 41, command: 'npm run dev' }, { id: 'pid:42', kind: 'shell' as const, state: 'running' as const, pid: 42, command: 'tsc --watch' }],
        idle_since: new Date(Date.now() - 31 * 60_000).toISOString(), can_ask: true, mode: 'remind' as const, created_at: new Date().toISOString(),
      };
      control.applyShellReminder(reminder);
      control.applyShellReminder({ ...reminder }); // the same session again: still one item
      expect(store.entries().map((e) => e.key)).toEqual(['sh:task:t1']);
      const [e] = store.entries();
      expect(e).toMatchObject({ kind: 'shells', tag: 'P3', title: '2 shells left running by Fix login', sessionId: 't1' });
      expect(e.meta).toContain('desk');
      expect(e.meta).toContain('idle 31m');

      store.open('sh:task:t1');
      const fixture = TestBed.createComponent(DecisionsDialogComponent);
      fixture.detectChanges();
      const root = fixture.nativeElement as HTMLElement;
      const card = root.querySelector('[data-testid="decision-shells"]')!;
      expect(card.querySelector('[data-testid="shells-list"]')?.textContent).toContain('npm run dev');
      expect(card.querySelector('[data-testid="shells-ask"]')).not.toBeNull();
      card.querySelector<HTMLButtonElement>('[data-testid="shells-keep"]')!.click();
      await flushMicrotasks();
      expect(api['keepShells']).toHaveBeenCalledWith('task', 't1');
      expect(store.entries()).toEqual([]);

      // An ended task can't be asked: no Ask button; Kill all kills every shell.
      control.applyShellReminder({ ...reminder, can_ask: false });
      store.open('sh:task:t1');
      fixture.detectChanges();
      const card2 = root.querySelector('[data-testid="decision-shells"]')!;
      expect(card2.querySelector('[data-testid="shells-ask"]')).toBeNull();
      card2.querySelector<HTMLButtonElement>('[data-testid="shells-kill"]')!.click();
      await flushMicrotasks();
      expect(api['shellAction']).toHaveBeenCalledWith('task', 't1', 'kill');
      // The hub's resolved update is idempotent.
      control.applyShellReminder({ ...reminder, resolved: true });
      expect(control.shellReminders()).toEqual([]);
    });

    it('the override card shows scope, duration, reason and consequences; Approve sends the note and moves on', async () => {
      const store = TestBed.inject(DecisionsStore);
      const control = TestBed.inject(ControlStore);
      TestBed.inject(FleetStore).upsertWorker(worker());
      control.applyOverride(override('o1'));
      control.applyOverride(override('o2', { created_at: new Date(Date.now() - 90_000).toISOString() }));
      store.open('o:o1');
      const fixture = TestBed.createComponent(DecisionsDialogComponent);
      fixture.detectChanges();
      const root = fixture.nativeElement as HTMLElement;
      const card = root.querySelector('[data-testid="decision-override"]')!;
      expect(card.getAttribute('data-override')).toBe('oo1');
      expect(card.querySelector('[data-testid="override-scope"]')?.textContent).toContain('desk: suspend max_sessions');
      expect(card.querySelector('[data-testid="override-duration"]')?.textContent).toContain('30m');
      expect(card.querySelector('[data-testid="override-reason"]')?.textContent).toContain('e2e suite');
      expect(card.querySelector('[data-testid="override-consequences"]')?.textContent).toContain('max_sessions');
      const note = card.querySelector<HTMLInputElement>('[data-testid="override-note"]')!;
      note.value = 'today only';
      note.dispatchEvent(new Event('input'));
      card.querySelector<HTMLButtonElement>('[data-testid="override-approve"]')!.click();
      await flushMicrotasks();
      expect(api['decideOverride']).toHaveBeenCalledWith('o1', 'approve', 'today only');
      expect(control.overrides().map((o) => o.id)).toEqual(['o2']);
      fixture.detectChanges();
      expect(root.querySelector('[data-testid="override-decided"]')?.textContent).toContain('Approved');
      vi.advanceTimersByTime(1300);
      expect(store.current()?.key).toBe('o:o2');
      fixture.destroy();
    });

    it('a confirm-mode policy card approves into a directive and deny drops it', async () => {
      const store = TestBed.inject(DecisionsStore);
      const control = TestBed.inject(ControlStore);
      const fleet = TestBed.inject(FleetStore);
      const proposal = (id: string, over: Partial<PolicyProposal> = {}): PolicyProposal => ({
        id, sid: `pp${id}`, kind: 'provider.disable', target: 'codex', summary: 'Disable Codex until 14:00 → fallback Claude',
        reason: 'quiet hours', status: 'pending', created_at: new Date().toISOString(), ...over,
      });
      api['approvePolicyProposal'] = vi.fn(async () => ({ id: 'd1', sid: 'dr1', kind: 'provider.disable', target: 'codex', created_at: new Date().toISOString(), provenance: 'user' }));
      api['denyPolicyProposal'] = vi.fn(async (id: string) => proposal(id, { status: 'denied' }));
      control.applyProposal(proposal('p1'));
      expect(store.entries().map((e) => e.key)).toEqual(['pp:p1']);
      expect(store.entries()[0].title).toContain('Disable Codex until 14:00');
      store.open('pp:p1');
      const fixture = TestBed.createComponent(DecisionsDialogComponent);
      fixture.detectChanges();
      const root = fixture.nativeElement as HTMLElement;
      const card = root.querySelector('[data-testid="decision-policy"]')!;
      expect(card.getAttribute('data-policy')).toBe('ppp1');
      expect(card.querySelector('[data-testid="policy-reason"]')?.textContent).toContain('quiet hours');
      card.querySelector<HTMLButtonElement>('[data-testid="policy-approve"]')!.click();
      await flushMicrotasks();
      expect(api['approvePolicyProposal']).toHaveBeenCalledWith('p1');
      expect(fleet.directives().map((d) => d.id)).toEqual(['d1']);
      expect(store.entries()).toEqual([]);
      fixture.detectChanges();
      expect(root.querySelector('[data-testid="policy-decided"]')?.textContent).toContain('Approved');

      control.applyProposal(proposal('p2'));
      store.open('pp:p2');
      fixture.detectChanges();
      root.querySelector<HTMLButtonElement>('[data-testid="policy-deny"]')!.click();
      await flushMicrotasks();
      expect(api['denyPolicyProposal']).toHaveBeenCalledWith('p2');
      expect(store.entries()).toEqual([]);
      fixture.destroy();
    });

    it('the veto card waits for the agent; only an escalated veto can be dismissed', async () => {
      const store = TestBed.inject(DecisionsStore);
      const control = TestBed.inject(ControlStore);
      control.applyVeto(veto('w', { status: 'delivered', delivered_at: new Date().toISOString(), delivered_to: 'the orchestrator (chat co)' }));
      store.open('v:w');
      const fixture = TestBed.createComponent(DecisionsDialogComponent);
      fixture.detectChanges();
      const root = fixture.nativeElement as HTMLElement;
      expect(root.querySelector('[data-testid="veto-waiting"]')).toBeTruthy();
      expect(root.querySelector('[data-testid="veto-steps"]')?.textContent).toContain('Told to the orchestrator (chat co)');
      expect(root.querySelector('[data-testid="veto-dismiss"]')).toBeNull();
      expect(root.querySelector('[data-testid="veto-ack"]')).toBeNull();

      control.applyVeto(veto('w', { status: 'escalated', escalated_at: new Date().toISOString(), delivered_at: new Date().toISOString() }));
      fixture.detectChanges();
      expect(root.querySelector('[data-testid="decision-veto"]')?.getAttribute('data-veto-status')).toBe('escalated');
      expect(root.querySelector('[data-testid="veto-escalated"]')?.textContent).toContain('Not acknowledged');
      root.querySelector<HTMLButtonElement>('[data-testid="veto-dismiss"]')!.click();
      await flushMicrotasks();
      expect(api['dismissVeto']).toHaveBeenCalledWith('w');
      expect(control.vetoes()).toEqual([]);
      fixture.detectChanges();
      expect(root.querySelector('[data-testid="veto-resolved"]')?.textContent).toContain('Dismissed by you');
      fixture.destroy();
    });

    it('the dialog moves with j/k and arrows, shows its position, and Esc closes it', async () => {
      const store = TestBed.inject(DecisionsStore);
      const questions = TestBed.inject(QuestionsStore);
      questions.apply(question('a', { impact: 'high' }));
      questions.apply(question('b', { impact: 'medium' }));
      store.open('q:b');
      const fixture = TestBed.createComponent(DecisionsDialogComponent);
      fixture.detectChanges();
      const root = fixture.nativeElement as HTMLElement;
      expect(root.querySelector('[data-testid="decisions-position"]')?.textContent).toContain('2 of 2');
      expect(root.querySelectorAll('[aria-current="step"]').length).toBe(1);
      const key = (k: string) => document.dispatchEvent(new KeyboardEvent('keydown', { key: k, bubbles: true, cancelable: true }));
      key('k');
      expect(store.current()?.key).toBe('q:a');
      key('ArrowRight');
      expect(store.current()?.key).toBe('q:b');
      key('Escape');
      expect(store.isOpen()).toBe(false);
      fixture.destroy();
    });

    it('the list item is one labelled button that opens the dialog on its entry', () => {
      const store = TestBed.inject(DecisionsStore);
      TestBed.inject(QuestionsStore).apply(question('a'));
      const fixture = TestBed.createComponent(DecisionItemComponent);
      fixture.componentRef.setInput('entry', store.entries()[0]);
      fixture.detectChanges();
      const btn = (fixture.nativeElement as HTMLElement).querySelector('button')!;
      expect(btn.getAttribute('aria-label')).toContain('Question (Waiting on you): Question a?');
      expect(btn.getAttribute('data-question')).toBe('qa');
      btn.click();
      expect(store.currentKey()).toBe('q:a');
    });

    it('mode surfaces: no native title tooltips; icon-only buttons are labelled', async () => {
      TestBed.inject(QuestionsStore).apply(question('a'));
      TestBed.inject(FleetStore).upsertWorker(worker());
      TestBed.inject(FleetStore).upsertTask(task('a', 'running'));
      const { DecisionsRailComponent } = await import('./work/decisions-rail.component');
      const { QueueRailComponent } = await import('./work/queue-rail.component');
      for (const cmp of [DecisionsRailComponent, QueueRailComponent, DecisionsDialogComponent]) {
        if (cmp === DecisionsDialogComponent) TestBed.inject(DecisionsStore).open('q:a');
        const fixture = TestBed.createComponent(cmp as never);
        fixture.detectChanges();
        const root = fixture.nativeElement as HTMLElement;
        expect(root.querySelectorAll('[title]').length).toBe(0);
        for (const b of Array.from(root.querySelectorAll('button'))) {
          const name = b.getAttribute('aria-label') || b.textContent?.trim();
          expect(name, b.outerHTML.slice(0, 120)).toBeTruthy();
        }
        fixture.destroy();
      }
    });

    it('queue toggles Project and Machine grouping and remembers the choice (SYR-HQ2YG)', async () => {
      localStorage.removeItem('syre.queue.view');
      TestBed.inject(FleetStore).upsertWorker(worker());
      TestBed.inject(FleetStore).upsertTask(task('a', 'running'));
      const { QueueRailComponent } = await import('./work/queue-rail.component');
      const fixture = TestBed.createComponent(QueueRailComponent);
      fixture.detectChanges();
      const root = fixture.nativeElement as HTMLElement;
      const btn = (v: string) => root.querySelector<HTMLButtonElement>(`[data-testid="queue-view"] [data-view="${v}"]`)!;
      expect(btn('project').getAttribute('aria-pressed')).toBe('true');
      expect(btn('machine').getAttribute('aria-pressed')).toBe('false');
      expect(root.querySelector('[data-project]')).toBeTruthy();
      expect(root.querySelector('[data-testid="live-project"]')).toBeNull();
      btn('machine').click();
      fixture.detectChanges();
      expect(btn('machine').getAttribute('aria-pressed')).toBe('true');
      expect(root.querySelector('[data-project]')).toBeNull();
      expect(root.querySelector('[data-machine]')).toBeTruthy();
      expect(root.querySelector('[data-testid="live-project"]')).toBeTruthy();
      expect(localStorage.getItem('syre.queue.view')).toBe('machine');
      fixture.destroy();
      const again = TestBed.createComponent(QueueRailComponent);
      again.detectChanges();
      expect(again.componentInstance.view()).toBe('machine');
      again.destroy();
      localStorage.removeItem('syre.queue.view');
    });

    it('queue renders collapsible indented child rows and orbits active children when collapsed (SYR-J8JNK)', async () => {
      localStorage.removeItem('syre.queue.view');
      const fleet = TestBed.inject(FleetStore);
      fleet.upsertWorker(worker());
      fleet.upsertTask(task('p-parent', 'running', { origin: 'external', project_id: '', agent: 'claude', title: 'Main claude session' }));
      fleet.upsertTask(
        task('p-child', 'running', {
          origin: 'external',
          project_id: '',
          agent: 'grok',
          title: 'Driven grok session',
          parent_task_id: 'p-parent',
        }),
      );
      const { QueueRailComponent } = await import('./work/queue-rail.component');
      const fixture = TestBed.createComponent(QueueRailComponent);
      const opened: string[] = [];
      fixture.componentInstance.open.subscribe((it) => opened.push(it.id));
      fixture.detectChanges();

      const root = fixture.nativeElement as HTMLElement;
      const childLines = root.querySelectorAll('[data-testid="child-line"]');
      expect(childLines.length).toBe(1);
      expect(childLines[0].textContent).toContain('Driven grok session');

      // Clicking the child row opens the child session.
      childLines[0].querySelector<HTMLButtonElement>('button.sy-queue-open')!.click();
      expect(opened).toEqual(['p-child']);

      // Collapsing hides the child list and shows an orbiting dot on the parent spinner.
      const toggle = root.querySelector<HTMLButtonElement>('[data-testid="children-toggle"]')!;
      expect(toggle.getAttribute('aria-expanded')).toBe('true');
      toggle.click();
      fixture.detectChanges();
      expect(toggle.getAttribute('aria-expanded')).toBe('false');
      expect(root.querySelectorAll('[data-testid="child-line"]').length).toBe(0);
      expect(root.querySelector('[data-testid="spinner-orbit"]')).not.toBeNull();
      fixture.destroy();
    });

    it('WorkStore counts working, queued and reviews from fleet and chats', async () => {
      const fleet = TestBed.inject(FleetStore);
      fleet.upsertWorker(worker());
      fleet.upsertTask(task('a', 'running'));
      fleet.upsertTask(task('b', 'queued'));
      TestBed.inject(OrchestratorStore).sessions.set([chat('c', 'working')]);
      const work = TestBed.inject(WorkStore);
      expect(work.counts()).toMatchObject({ working: 2, queued: 1, review: 0 });
      // Expedite lives on the hub: the call's (or a pushed) review moves the card.
      const review = (expedite: boolean) => ({ id: 'rv1', sid: 'rv1', task_id: 'a', expedite, created_at: '', updated_at: new Date().toISOString() });
      api['setExpedite'] = vi.fn(async (_kind: string, _id: string, on: boolean) => ({ review: review(on) }));
      await work.toggleExpedite('a');
      expect(api['setExpedite']).toHaveBeenCalledWith('task', 'a', true);
      expect(work.board().expedite.running.map((i) => i.id)).toEqual(['a']);
      // Another client takes it out: the pushed review wins.
      vi.setSystemTime(Date.now() + 1000);
      fleet.upsertReview(review(false));
      expect(work.board().expedite.running).toEqual([]);
      expect(work.isExpedited('a')).toBe(false);
    });

    it('WorkStore takes review decisions from the hub, not this browser', async () => {
      const fleet = TestBed.inject(FleetStore);
      fleet.upsertWorker(worker());
      const changes = JSON.stringify({ commits: ['abc fix'] });
      fleet.upsertTask(task('v', 'completed', { git_summary_json: changes, completed_at: new Date().toISOString() }));
      const work = TestBed.inject(WorkStore);
      expect(work.reviews().map((i) => i.id)).toEqual(['v']);
      const decided = { id: 'rv2', sid: 'rv2', task_id: 'v', decision: 'approved' as const, delivery_mode: 'keep_branch' as const, delivery_status: 'delivered' as const, expedite: false, created_at: '', updated_at: new Date().toISOString() };
      api['reviewTask'] = vi.fn(async () => ({ review: decided }));
      const res = await work.review('v', 'approved');
      expect(api['reviewTask']).toHaveBeenCalledWith('v', 'approved', undefined);
      expect(res.review.delivery_status).toBe('delivered');
      expect(work.reviews()).toEqual([]);
      expect(work.byId()['v'].column).toBe('done');
      expect(localStorage.length).toBe(0);
    });
  });
});

describe('wall', () => {
  beforeEach(() => localStorage.clear());

  it('pages without reordering and keeps the user order of pins', () => {
    expect(tilesPerPage('1x2')).toBe(2);
    expect(tilesPerPage('3x3')).toBe(9);
    expect(pageOf([1, 2, 3, 4, 5], '1x2', 2)).toEqual([5]);
    expect(pageCount(10, '3x3')).toBe(2);
    TestBed.configureTestingModule({});
    const wall = TestBed.inject(ObserveStore);
    wall.pin('a');
    wall.pin('b');
    wall.pin('a');
    expect(wall.pinned()).toEqual(['a', 'b']);
    wall.move('b', -1);
    expect(wall.pinned()).toEqual(['b', 'a']);
    wall.prune((id) => id === 'a');
    expect(wall.pinned()).toEqual(['a']);
    TestBed.resetTestingModule();
  });

  it('suggests asking and running queue work, never observed or queued sessions', () => {
    const items = buildWorkItems(
      inputs({ tasks: [task('r', 'running'), task('w', 'waiting_input'), task('q', 'queued'), task('o', 'running', { origin: 'external' })] }),
    );
    expect(suggestTiles(items, [], 4)).toEqual(['w', 'r']);
    expect(suggestTiles(items, ['w'], 4)).toEqual(['r']);
  });
});

describe('review', () => {
  it('reads receipts from git, milestones and the summary', () => {
    const [it] = buildWorkItems(
      inputs({ tasks: [task('v', 'completed', { summary: 'All good', git_summary_json: JSON.stringify({ commits: ['abc fix'], dirty_files: ['?? x.go'] }) })] }),
    );
    const r = receiptsFor(it, [{ id: 1, task_id: 'v', kind: 'milestone', message: 'Tests pass', created_at: '' }]);
    expect(r.map((x) => x.text)).toEqual(['abc fix', 'Uncommitted: x.go', 'Tests pass', 'All good']);
  });
});

describe('view shell', () => {
  it('maps keys 1–5 to views unless typing, modified or in a dialog/terminal', () => {
    const base = { metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, defaultPrevented: false, target: document.body };
    expect(viewForKey({ ...base, key: '2' })).toBe('plan');
    expect(viewForKey({ ...base, key: '3' })).toBe('ship');
    expect(viewForKey({ ...base, key: '4' })).toBe('fleet');
    expect(viewForKey({ ...base, key: '5' })).toBe('observe');
    expect(viewForKey({ ...base, key: '6' })).toBeNull();
    expect(viewForKey({ ...base, key: '1', metaKey: true })).toBeNull();
    expect(viewForKey({ ...base, key: '1', target: document.createElement('textarea') })).toBeNull();
  });

  it('maps ⌘B / ⌥⌘B (Ctrl+B / Ctrl+Alt+B off Apple) to the left and right panels', () => {
    const base = { key: 'b', code: 'KeyB', metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, defaultPrevented: false, target: document.body };
    // Apple: ⌘, never Ctrl (Ctrl+B is the shell's and tmux's).
    expect(panelForKey({ ...base, metaKey: true }, true)).toBe('left');
    expect(panelForKey({ ...base, metaKey: true, altKey: true, key: '∫' }, true)).toBe('right');
    expect(panelForKey({ ...base, ctrlKey: true }, true)).toBeNull();
    expect(panelForKey({ ...base, metaKey: true, shiftKey: true }, true)).toBeNull();
    expect(panelForKey({ ...base, metaKey: true, key: 'x', code: 'KeyB' }, true)).toBeNull();
    // Elsewhere: Ctrl, never the Windows/Super key.
    expect(panelForKey({ ...base, ctrlKey: true }, false)).toBe('left');
    expect(panelForKey({ ...base, ctrlKey: true, altKey: true }, false)).toBe('right');
    expect(panelForKey({ ...base, metaKey: true }, false)).toBeNull();
    expect(panelForKey(base, false)).toBeNull();
    // Works while typing; not in a dialog, nor in a terminal where Ctrl+B is the shell's.
    expect(panelForKey({ ...base, metaKey: true, target: document.createElement('textarea') }, true)).toBe('left');
    const term = document.createElement('div');
    term.className = 'xterm';
    const inTerm = term.appendChild(document.createElement('textarea'));
    expect(panelForKey({ ...base, ctrlKey: true, target: inTerm }, false)).toBeNull();
    expect(panelForKey({ ...base, metaKey: true, target: inTerm }, true)).toBe('left');
    const dialog = document.createElement('div');
    dialog.setAttribute('aria-modal', 'true');
    const inDialog = dialog.appendChild(document.createElement('button'));
    expect(panelForKey({ ...base, metaKey: true, target: inDialog }, true)).toBeNull();

    expect(shortcutLabel('b', true, true)).toBe('⌥⌘B');
    expect(shortcutLabel('b', false, false)).toBe('Ctrl+B');
    expect(shortcutLabel('b', true, false)).toBe('Ctrl+Alt+B');
    expect(ariaShortcut('b', true, true)).toBe('Meta+Alt+B');
    expect(ariaShortcut('b', false, false)).toBe('Control+B');
    expect(isApplePlatform({ platform: 'MacIntel', userAgent: '' })).toBe(true);
    expect(isApplePlatform({ platform: 'Win32', userAgent: '' })).toBe(false);
    expect(isApplePlatform({ platform: 'Linux x86_64', userAgent: '' })).toBe(false);
  });

  it('matches /view and /view/<sid> with one route', () => {
    const seg = (p: string) => new UrlSegment(p, {});
    const m = viewMatcher('work');
    expect(m([seg('work')])?.posParams).toEqual({});
    expect(m([seg('work'), seg('tabc12')])?.posParams?.['sid'].path).toBe('tabc12');
    expect(m([seg('plan')])).toBeNull();
    expect(m([seg('work'), seg('a'), seg('b')])).toBeNull();
  });

  it('renders views as a left-most VS Code-style Nav Bar outside the top header', async () => {
    @Component({ standalone: true, template: '' })
    class DummyViewComponent {}

    await TestBed.configureTestingModule({
      imports: [ViewShellComponent],
      providers: [
        provideRouter(VIEWS.map((v) => ({ path: v.id, component: DummyViewComponent }))),
        { provide: ApiClientService, useValue: { get: vi.fn(), post: vi.fn(), setUnauthorizedHandler: vi.fn() } },
      ],
    }).compileComponents();

    const router = TestBed.inject(Router);
    await router.navigate(['/plan']);

    const fixture = TestBed.createComponent(ViewShellComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const header = el.querySelector('[data-testid="view-header"]')!;
    const bar = el.querySelector<HTMLElement>('[data-testid="nav-bar"]')!;
    expect(bar).toBeTruthy();
    expect(bar.getAttribute('aria-label')).toBe('Views');
    expect(header.contains(bar)).toBe(false);

    const links = Array.from(bar.querySelectorAll<HTMLAnchorElement>('a[data-view]'));
    expect(links.map((a) => a.getAttribute('data-view'))).toEqual(['work', 'plan', 'ship', 'fleet', 'observe']);
    expect(links.map((a) => a.getAttribute('aria-label'))).toEqual(['Work', 'Plan', 'Ship', 'Fleet', 'Observe']);
    expect(links.map((a) => a.getAttribute('aria-keyshortcuts'))).toEqual(['1', '2', '3', '4', '5']);
    for (const link of links) {
      const svg = link.querySelector('svg');
      expect(svg).toBeTruthy();
      expect(svg?.getAttribute('width')).toBe('24');
      expect(svg?.getAttribute('height')).toBe('24');
    }

    expect(bar.querySelector('[data-view="plan"]')?.getAttribute('aria-current')).toBe('page');
    expect(bar.querySelector('[data-view="work"]')?.getAttribute('aria-current')).toBeNull();

    // VS Code's layout: Syre mark, Settings at the Nav Bar's foot, and the status
    // bar as the shell's last row, under the Nav Bar, with the connection dot first.
    const home = header.querySelector('[aria-label="Syre home"]')!;
    expect(home.querySelector('img')?.getAttribute('src')).toBe('logo.svg');
    expect(home.textContent?.trim()).toBe('');
    expect(bar.lastElementChild!.getAttribute('data-testid')).toBe('nav-settings');
    expect(bar.lastElementChild!.getAttribute('aria-label')).toBe('Settings');
    const strip = el.querySelector(':scope > sy-fleet-strip')!;
    expect(strip).toBeTruthy();
    expect(strip.querySelector('footer > [data-testid="connection-dot"]')!.getAttribute('aria-label')).toBe('Not connected to the hub');

    fixture.destroy();
    TestBed.resetTestingModule();
  });

  it('has VS Code layout buttons that show and hide the view\'s side panels and remember it', async () => {
    @Component({ standalone: true, template: '' })
    class DummyViewComponent {}
    localStorage.removeItem('syre.panels.hidden');

    await TestBed.configureTestingModule({
      imports: [ViewShellComponent],
      providers: [
        provideRouter(VIEWS.map((v) => ({ path: v.id, component: DummyViewComponent }))),
        { provide: ApiClientService, useValue: { get: vi.fn(), post: vi.fn(), setUnauthorizedHandler: vi.fn() } },
      ],
    }).compileComponents();

    const router = TestBed.inject(Router);
    const ui = TestBed.inject(ViewUiStore);
    await router.navigate(['/work']);
    const fixture = TestBed.createComponent(ViewShellComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    const buttons = () => Array.from(el.querySelectorAll<HTMLButtonElement>('[data-testid="layout-buttons"] button'));
    expect(buttons().map((b) => [b.dataset['panel'], b.getAttribute('aria-label'), b.getAttribute('aria-pressed')])).toEqual([
      ['left', 'Work Queue panel', 'true'],
      ['right', 'Decisions panel', 'true'],
    ]);
    // Each shows at the widths its panel does: Work Queue from lg, Decisions from md.
    expect(buttons()[0].className).toContain('lg:inline-flex');
    expect(buttons()[1].className).not.toContain('lg:inline-flex');
    // VS Code's keys, named for assistive tech (jsdom isn't a Mac: Ctrl).
    expect(buttons().map((b) => b.getAttribute('aria-keyshortcuts'))).toEqual(['Control+B', 'Control+Alt+B']);

    buttons()[0].click();
    fixture.detectChanges();
    expect(ui.panelOpen('work', 'left')).toBe(false);
    expect(ui.panelOpen('work', 'right')).toBe(true);
    expect(buttons()[0].getAttribute('aria-pressed')).toBe('false');
    expect(JSON.parse(localStorage.getItem('syre.panels.hidden')!)).toEqual(['work:left']);

    // Plan has only the Review panel on the right; Fleet has none.
    await router.navigate(['/plan']);
    fixture.detectChanges();
    expect(buttons().map((b) => b.getAttribute('aria-label'))).toEqual(['Review panel']);
    await router.navigate(['/fleet']);
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="layout-buttons"]')).toBeNull();

    ui.togglePanel('work', 'left');
    expect(localStorage.getItem('syre.panels.hidden')).toBe('[]');

    fixture.destroy();
    TestBed.resetTestingModule();
    localStorage.removeItem('syre.panels.hidden');
  });

  it('shows "Syre" and logo in the overlay titlebar on Windows and Linux only', async () => {
    @Component({ standalone: true, template: '' })
    class DummyModeComponent {}

    const cases: { name: string; info?: SyreHostInfo; expectLogo: boolean; expectTitle: boolean }[] = [
      {
        name: 'windows overlay',
        info: { platform: 'windows', bridge: 'webview2', version: '1.0.0', titleBar: { style: 'overlay', insetLeft: 0, controls: 'windows' } },
        expectLogo: true,
        expectTitle: true,
      },
      {
        name: 'linux gtk4 overlay',
        info: { platform: 'linux', bridge: 'webkit', version: '1.0.0', titleBar: { style: 'overlay', insetLeft: 0, insetRight: 110 } },
        expectLogo: true,
        expectTitle: true,
      },
      {
        name: 'linux non-csd',
        info: { platform: 'linux', bridge: 'webkit', version: '1.0.0' },
        expectLogo: false,
        expectTitle: false,
      },
      {
        name: 'macos overlay',
        info: { platform: 'macos', bridge: 'webkit', version: '1.0.0', titleBar: { style: 'overlay', insetLeft: 84 } },
        expectLogo: false,
        expectTitle: false,
      },
      {
        name: 'browser',
        info: undefined,
        expectLogo: true,
        expectTitle: false,
      },
    ];

    for (const c of cases) {
      await TestBed.configureTestingModule({
        imports: [ViewShellComponent],
        providers: [
          provideRouter(VIEWS.map((v) => ({ path: v.id, component: DummyModeComponent }))),
          { provide: ApiClientService, useValue: { get: vi.fn(), post: vi.fn(), setUnauthorizedHandler: vi.fn() } },
          {
            provide: HOST_WINDOW,
            useValue: {
              __syreHost: c.info,
              addEventListener: vi.fn(),
              chrome: { webview: { postMessage: vi.fn() } },
              webkit: { messageHandlers: { syre: { postMessage: vi.fn() } } },
            },
          },
        ],
      }).compileComponents();

      const router = TestBed.inject(Router);
      await router.navigate(['/work']);

      const fixture = TestBed.createComponent(ViewShellComponent);
      fixture.detectChanges();
      await fixture.whenStable();
      fixture.detectChanges();

      const header = (fixture.nativeElement as HTMLElement).querySelector('[data-testid="view-header"]')!;
      const home = header.querySelector('[aria-label="Syre home"]')!;
      const title = header.querySelector('[data-testid="titlebar-title"]');

      expect(Boolean(home.querySelector('img')), `${c.name}: logo`).toBe(c.expectLogo);
      if (c.expectTitle) {
        expect(title?.textContent?.trim(), `${c.name}: title text`).toBe('Syre');
        expect(home.contains(title), `${c.name}: title outside <a> so it drags`).toBe(false);
      } else {
        expect(title, `${c.name}: no title`).toBeNull();
      }

      fixture.destroy();
      TestBed.resetTestingModule();
    }
  });
});
