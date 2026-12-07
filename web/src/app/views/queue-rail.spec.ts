import { formatResetTime } from '../core/models/agent-usage';
import { TestBed } from '@angular/core/testing';
import { describe, expect, it, vi } from 'vitest';
import { signal } from '@angular/core';
import { LoadHistory, SessionActivity, SessionStall } from '../core/models/activity.models';
import { ChatSession, QueueItem, PolicyDirective, Project, Task, Worker } from '../core/models/syre.models';
import { ApiClientService } from '../core/services/api-client.service';
import { ControlStore } from '../core/state/control.store';
import { FleetStore } from '../core/state/fleet.store';
import { DecisionsStore } from '../core/state/decisions.store';
import { IssueStore } from '../core/state/issue.store';
import { WorkStore } from '../core/state/work.store';
import { ViewUiStore } from './view-ui.store';
import { QueueRailComponent } from './work/queue-rail.component';
import { extractLastParagraph, groupWork } from '../core/state/activity-logic';
import { WorkItem, buildWorkItems } from '../core/state/work-logic';
import { ActivitySpinnerComponent, LoadAvatarComponent } from '../shared/activity-spinner.component';
import {
  activityPhrase,
  describeActivity,
  describeDetail,
  describeSpinner,
  formatElapsed,
  loadFill,
  machineInitials,
  orbitDots,
  rippleSeconds,
  spinnerDetailOf,
  spinnerStateOf,
  withDetail,
} from '../shared/spinner-logic';
import {
  DONE_FADE_MS,
  DONE_FADE_OUT_MS,
  DONE_HOLD_MS,
  SCOREBOARD_WINDOW_MS,
  UNASSIGNED_KEY,
  buildMachineStory,
  buildStory,
  formatMachineOsTooltip,
  formatPredictedPlacement,
  formatRelativeAge,
  formatWaitBadge,
  nextStoryTransitionAt,
  queuedLabel,
} from './work/queue-logic';
import {
  askAvailability,
  clockSkewNote,
  clockSkewText,
  describeStrip,
  accountProviderNote,
  directiveBadgeText,
  providerDirectiveText,
  providerDirectiveTooltip,
  loadStrip,
  loadText,
  machineBadge,
  machineRows,
  offlineText,
  queueReasons,
  shellChip,
  shellRows,
  spoolNote,
  spoolSummary,
  subagentChip,
  subagentText,
  transportHint,
  transportIcon,
  transportLabel,
  windowsStartText, machineRole, roleBadge } from './fleet/fleet-logic';

const NOW = Date.parse('2026-11-23T15:00:00Z');
const iso = (ms: number) => new Date(ms).toISOString();

const worker = (id: string, name: string, over: Partial<Worker> = {}): Worker =>
  ({ id, sid: `m${id}`, name, host_group: '', os: 'linux', arch: 'amd64', isolation: 'host', permission_mode: 'full_access', agents: ['claude', 'codex'], tags: {}, status: 'online', last_seen_at: iso(NOW), ...over }) as Worker;

const task = (id: string, status: Task['status'], over: Partial<Task> = {}): Task =>
  ({ id, sid: `t${id}`, worker_id: 'w1', agent: 'claude', status, prompt: `Do ${id}`, title: `Task ${id}`, workdir: '/src/jk', effective_dir: '', origin: 'orchestrator', project_id: 'p1', created_at: iso(NOW - 3600_000), started_at: iso(NOW - 3000_000), ...over }) as Task;

const act = (task_id: string, state: SessionActivity['state'], over: Partial<SessionActivity> = {}): SessionActivity => ({ task_id, state, since: iso(NOW - 10_000), at: iso(NOW - 5_000), ...over });

const project: Project = { id: 'p1', sid: 'p1', name: 'JumpKick', headline: 'Adding remote cache capabilities' } as Project;

function storyFor(tasks: Task[], acts: SessionActivity[], chats: ChatSession[] = [], workers = [worker('w1', 'desk'), worker('w2', 'mini-pc')], now = NOW, stallOf?: (key: string) => SessionStall | undefined) {
  const byKey = Object.fromEntries(acts.map((a) => [a.chat_id ? `chat:${a.chat_id}` : `task:${a.task_id}`, a]));
  const groups = groupWork({ projects: [project], repos: [], workers, tasks, chats, activityOf: (k) => byKey[k] });
  const wById = Object.fromEntries(workers.map((w) => [w.id, w]));
  const items: WorkItem[] = buildWorkItems({ tasks, chats, workers: wById, projects: [project], repos: [], questions: [], holds: [], interactive: () => false, reviewed: {}, now });
  return buildStory({
    groups,
    items: Object.fromEntries(items.map((i) => [i.id, i])),
    allItems: items,
    workers: wById,
    load: { w1: { score: 0.58, raw: 0.6, level: 'medium', cause: 'cpu', updated_at: iso(now) } },
    now,
    today: now - 10 * 3600_000,
    stallOf,
  });
}

function machineStoryFor(tasks: Task[], acts: SessionActivity[], workers = [worker('w1', 'desk'), worker('w2', 'mini-pc')]) {
  const projects = storyFor(tasks, acts, [], workers);
  const wById = Object.fromEntries(workers.map((w) => [w.id, w]));
  const load = { w1: { score: 0.58, raw: 0.6, level: 'medium' as const, cause: 'cpu' as const, updated_at: iso(NOW) } };
  return { projects, machines: buildMachineStory(projects, { workers: wById, load }) };
}

describe('spinner logic', () => {
  it('maps activity and control to ring states', () => {
    expect(spinnerStateOf({ state: 'working' })).toBe('working');
    expect(spinnerStateOf({ state: 'blocked' })).toBe('held');
    expect(spinnerStateOf({ state: 'thinking' }, 'YOU')).toBe('you');
    expect(spinnerStateOf({ state: 'thinking' }, 'HELD')).toBe('held');
    expect(spinnerStateOf(undefined)).toBe('done');
    // A parent waiting on its sub-agents: a plain grey ring; a sub-agent asking: amber.
    expect(spinnerStateOf({ state: 'working', waiting: true })).toBe('waiting');
    expect(spinnerStateOf({ state: 'working', waiting: true, nodes: [{ id: 'a', kind: 'subagent', state: 'asking' }] })).toBe('asking');
    expect(spinnerStateOf({ state: 'done', nodes: [{ id: 'a', kind: 'subagent', state: 'asking' }] })).toBe('asking');
    expect(spinnerStateOf({ state: 'done', nodes: [{ id: 'a', kind: 'subagent', state: 'working' }] })).toBe('waiting');
    expect(spinnerStateOf({ state: 'done', nodes: [{ id: 'a', kind: 'subagent', state: 'done' }] })).toBe('done');
  });

  it('derives shells and sub-agents for the badge, dots and words', () => {
    expect(spinnerDetailOf({ state: 'thinking' })).toBeNull();
    const d = spinnerDetailOf({
      state: 'thinking',
      nodes: [
        { id: 'p1', kind: 'shell', state: 'running' },
        { id: 'p2', kind: 'shell', state: 'running' },
        { id: 'p3', kind: 'shell', state: 'idle' },

        { id: 'a', kind: 'subagent', state: 'working' },
        { id: 'b', kind: 'subagent', state: 'speaking' },
      ],
    });
    expect(d).toEqual({ shells: 3, shellsBusy: 2, subs: ['working', 'speaking'] });
    expect(describeDetail(d)).toBe('2 agents · 3 shells (2 busy)');
    // The mockup's hover text.
    expect(describeSpinner('thinking', [{ name: 'desk', load: 0.55, cause: 'cpu' }], { detail: d })).toBe(
      'desk · medium 55% · cpu — thinking · 2 agents · 3 shells (2 busy)',
    );
    expect(describeActivity('thinking', { agent: 'agy', detail: d })).toBe('Antigravity · thinking · 2 agents · 3 shells (2 busy)');
    // Done: shells left running and background sub-agents stay.
    expect(spinnerDetailOf({ state: 'done', nodes: [{ id: 'p', kind: 'shell', state: 'idle', dangling: true }, { id: 'a', kind: 'subagent', state: 'working' }] })).toEqual({ shells: 1, shellsBusy: 0, subs: ['working'] });
    // Four dots, then "+N".
    const o = orbitDots(['working', 'working', 'thinking', 'speaking', 'working', 'thinking']);
    expect(o.dots.length).toBe(4);
    expect(o.more).toBe(2);
    expect(o.dots.map((x) => x.angle)).toEqual([30, 120, 210, 300]);
    // Line text: counts replace a generic phrase, follow a specific one.
    expect(withDetail('thinking…', 'thinking', d)).toBe('2 agents · 3 shells');
    expect(withDetail('running tests', 'working', d)).toBe('running tests · 2 agents · 3 shells');
    expect(withDetail('done 3m ago', 'done', { shells: 2, shellsBusy: 0, subs: [] })).toBe('done 3m ago · 2 shells left running');
    expect(withDetail('asks you: x', 'asking', d)).toBe('asks you: x');
    expect(activityPhrase('asking', undefined, 'Sub-agent “Docs” asks: Allow Write?', 0)).toBe('Sub-agent “Docs” asks: Allow Write?');
  });

  it('draws the shell badge and the orbiting sub-agent dots', async () => {
    const f = TestBed.createComponent(ActivitySpinnerComponent);
    f.componentRef.setInput('state', 'waiting');
    f.componentRef.setInput('machines', [{ name: 'desk', load: 0.55, cause: 'cpu' }]);
    f.componentRef.setInput('detail', { shells: 3, shellsBusy: 2, subs: ['working', 'speaking', 'thinking', 'asking', 'working'] });
    await f.whenStable();
    const el = f.nativeElement as HTMLElement;
    expect(el.querySelector('.sy-sp-ring')?.getAttribute('data-ring')).toBe('waiting');
    expect(el.querySelector('[data-testid="spinner-shells"]')?.textContent?.trim()).toBe('❯3');
    expect(el.querySelector('.sy-sp-shells-busy')).not.toBeNull();
    expect(el.querySelectorAll('.sy-sp-dot').length).toBe(4);
    expect(el.querySelector('[data-testid="spinner-more"]')?.textContent?.trim()).toBe('+1');
    expect(el.getAttribute('aria-label')).toBe('desk · medium 55% · cpu — waiting on sub-agents · 5 agents · 3 shells (2 busy)');
    // Idle shells: a still badge; none: no badge.
    f.componentRef.setInput('detail', { shells: 1, shellsBusy: 0, subs: [] });
    await f.whenStable();
    expect(el.querySelector('.sy-sp-shells-busy')).toBeNull();
    expect(el.querySelectorAll('.sy-sp-dot').length).toBe(0);
    f.componentRef.setInput('detail', null);
    await f.whenStable();
    expect(el.querySelector('[data-testid="spinner-shells"]')).toBeNull();
  });

  it('makes initials, load fills and descriptions', () => {
    expect(machineInitials('mini-pc')).toBe('mp');
    expect(machineInitials('desk')).toBe('dk');
    expect(machineInitials('wsl')).toBe('wl');
    expect(machineInitials('')).toBe('··');
    expect(loadFill(0.1).drift).toBe('14s');
    expect(loadFill(0.97).drift).toBe('4.5s');
    expect(loadFill(null).drift).toBe('0s');
    expect(describeSpinner('working', [{ name: 'desk', load: 0.55, cause: 'cpu' }])).toBe('desk · medium 55% · cpu — working');
    expect(describeSpinner('queued', [])).toBe('queued · not placed yet');
    expect(describeSpinner('speaking', [{ name: 'mac', load: 0.9 }], { tps: 38.4 })).toContain('outputting 38 tok/s');
    expect(activityPhrase('thinking', undefined, undefined, 0)).toBe('thinking…');
    expect(activityPhrase('speaking', 38.4, undefined, 0)).toBe('outputting · 38 tok/s');
    expect(activityPhrase('done', undefined, 'Ready', 3 * 60_000)).toBe('done 3m ago');
    expect(activityPhrase('done', undefined, 'Cancelled', 0)).toBe('Cancelled · done just now');
    expect(activityPhrase('queued', undefined, undefined, 0)).toBe('');
    expect(rippleSeconds(80)).toBe(0.5);
    expect(rippleSeconds(0)).toBe(1.5);
    expect(formatElapsed(29_000)).toBe('');
    expect(formatElapsed(45_000)).toBe('45s');
    expect(formatElapsed(125_000)).toBe('2m');
    expect(formatElapsed(3_900_000)).toBe('1h 5m');
  });

  it('renders an accessible spinner with a badge and a second machine', async () => {
    const f = TestBed.createComponent(ActivitySpinnerComponent);
    f.componentRef.setInput('state', 'asking');
    f.componentRef.setInput('machines', [
      { name: 'desk', load: 0.3, cause: 'cpu' },
      { name: 'gpu-box', load: 0.93, cause: 'gpu' },
    ]);
    await f.whenStable();
    const el = f.nativeElement as HTMLElement;
    expect(el.getAttribute('role')).toBe('img');
    expect(el.getAttribute('aria-label')).toBe('desk · light 30% · cpu + gpu-box · heavy 93% · gpu — asks you');
    expect(el.querySelector('.sy-sp-badge')?.textContent).toBe('?');
    expect(el.querySelector('.sy-sp-second')?.textContent?.trim()).toBe('gb');
    expect(el.querySelector('.sy-sp-avatar')?.textContent?.trim()).toBe('dk');
  });

  it('renders agentMark inside the load gradient with a focused activity tooltip', async () => {
    const f = TestBed.createComponent(ActivitySpinnerComponent);
    f.componentRef.setInput('state', 'thinking');
    f.componentRef.setInput('agent', 'agy');
    f.componentRef.setInput('agentMark', true);
    f.componentRef.setInput('machines', [{ name: 'Daybreak', load: 0.29, cause: 'cpu', os: 'linux' }]);
    f.componentRef.setInput('detail', { shells: 0, shellsBusy: 0, subs: ['working', 'thinking'] });
    await f.whenStable();
    const el = f.nativeElement as HTMLElement;
    const avatar = el.querySelector('.sy-sp-avatar') as HTMLElement;
    expect(avatar.classList.contains('sy-sp-neutral')).toBe(false);
    expect(avatar.classList.contains('sy-sp-drift')).toBe(true);
    expect(avatar.querySelector('.sy-sp-agent')).not.toBeNull();
    expect(el.getAttribute('aria-label')).toBe('Antigravity · thinking · 2 agents');
  });

  it('formats the multi-line OS machine tooltip with normalized free CPU and memory', () => {
    const w: Worker = {
      ...worker('w1', 'Daybreak'),
      metrics: { cpu_percent: 18, mem_used_mb: 20480, mem_total_mb: 32768, loadavg: 1.2 },
    };
    const tip = formatMachineOsTooltip(w, { score: 0.29, raw: 0.29, level: 'light', cause: 'cpu', updated_at: '' }, 'agy', 1);
    expect(tip.title).toBe('Daybreak · Antigravity');
    expect(tip.body).toBe('Load: light · Active: 1\nMem: 12 GiB free · CPU: 82% free');

    // All cores maxed out (100% CPU used) -> 0% CPU free.
    const maxed: Worker = { ...w, metrics: { cpu_percent: 100, mem_used_mb: 32256, mem_total_mb: 32768, loadavg: 16 } };
    const maxedTip = formatMachineOsTooltip(maxed, { score: 0.95, raw: 1, level: 'heavy', cause: 'cpu', updated_at: '' }, 'claude', 4);
    expect(maxedTip.title).toBe('Daybreak · Claude');
    expect(maxedTip.body).toBe('Load: heavy · Active: 4\nMem: 512 MiB free · CPU: 0% free');

    // Offline and unplaced fallbacks.
    expect(formatMachineOsTooltip({ ...w, status: 'offline' }, undefined, 'agy', 0)).toEqual({
      title: 'Daybreak · Antigravity',
      body: 'Offline',
    });
    expect(formatMachineOsTooltip(undefined, undefined, 'agy', 0)).toEqual({
      title: 'Antigravity',
      body: 'Not placed on a machine yet',
    });
  });
});

describe('queue story', () => {
  it('tells each project: headline, bar, summary, in-flight, queued, fading done', () => {
    const tasks = [
      task('a', 'running'),
      task('b', 'running', { worker_id: 'w2' }),
      task('c', 'waiting_input'),
      task('q1', 'queued', { worker_id: '', created_at: iso(NOW - 100) }),
      task('q2', 'queued', { worker_id: '' }),
      task('d', 'completed', { completed_at: iso(NOW - 90_000) }),
      task('old', 'completed', { completed_at: iso(NOW - 3600_000) }),
    ];
    const story = storyFor(tasks, [act('a', 'working', { label: 'Run: go test ./...' }), act('b', 'speaking', { tokens_per_sec: 38 })]);
    expect(story.map((p) => p.name)).toEqual(['JumpKick']);
    const p = story[0];
    expect(p.headline).toBe('Adding remote cache capabilities');
    expect(p.headlineByOrchestrator).toBe(true);
    expect(p.bar).toEqual({ done: 2, running: 2, needsYou: 1, queued: 2 });
    expect(p.summary).toBe('3 in flight on 2 machines · 2 queued · 1 needs you · 2 done today');
    expect(p.inFlight[0].state).toBe('asking');
    expect(new Set(p.inFlight.map((l) => l.state))).toEqual(new Set(['asking', 'working', 'speaking']));
    const a = p.inFlight.find((l) => l.id === 'a')!;
    expect(a.now).toBe('Run: go test ./...');
    expect(a.machines).toEqual([{ name: 'desk', load: 0.58, cause: 'cpu', os: 'linux' }]);
    expect(p.inFlight.find((l) => l.id === 'b')!.machines[0].load).toBeNull();
    expect(p.queued.map((l) => l.id)).toEqual(['q1', 'q2']);
    expect(p.queued[0].machines).toEqual([]);
    expect(queuedLabel(p)).toBe('2 queued · next: Task q1');
    // Done 1 minute ago shows (fading); done an hour ago doesn't.
    expect(p.done.map((l) => l.id)).toEqual(['d']);
    expect(p.done[0].opacity).toBeLessThan(0.75);
    expect(p.done[0].opacity).toBeGreaterThan(0.35);
  });

  it('drops a project whose work finished more than the fade window ago', () => {
    const story = storyFor([task('d', 'completed', { completed_at: iso(NOW - DONE_FADE_MS - 1000) })], []);
    expect(story).toEqual([]);
  });

  it('puts observed sessions under External Agents and excludes manual terminals', () => {
    const tasks = [
      task('o', 'running', { origin: 'external', project_id: '', workdir: '/tmp/scratch' }),
      task('sh', 'running', { agent: 'shell', session_kind: 'terminal', project_id: '', prompt: '' }),
    ];
    const story = storyFor(tasks, [act('o', 'working', { coarse: true, source: 'hook' })]);
    expect(story.map((p) => p.name)).toEqual(['External Agents']);
    const other = story[0];
    expect(other.headline).toBe('Sessions you started yourself');
    const o = other.inFlight.find((l) => l.id === 'o')!;
    expect(o.coarse).toBe(true);
    expect(other.inFlight.find((l) => l.id === 'sh')).toBeUndefined();
  });

  it('keeps idle managed and observed sessions listed, quietly, until they end', () => {
    const lastTurn = { since: iso(NOW - 12 * 60_000), at: iso(NOW - 12 * 60_000) };
    const tasks = [
      // A managed session between turns, long after any fade window.
      task('m', 'idle'),
      // An observed session at its prompt.
      task('o', 'idle', { origin: 'external', project_id: '', workdir: '/tmp/x' }),
      // An observed session that ended.
      task('gone', 'completed', { origin: 'external', project_id: '', workdir: '/tmp/x', completed_at: iso(NOW - 60_000) }),
      task('busy', 'running'),
    ];
    const story = storyFor(tasks, [act('m', 'done', lastTurn), act('o', 'done', { coarse: true, ...lastTurn }), act('gone', 'done'), act('busy', 'working')]);
    const jk = story.find((p) => p.name === 'JumpKick')!;
    const m = jk.inFlight.find((l) => l.id === 'm')!;
    expect(m.state).toBe('idle');
    expect(m.opacity).toBe(1);
    expect(m.now).toBe('idle · last turn 12m ago');
    // Idle isn't running: the bar and summary count it apart.
    expect(jk.bar.running).toBe(1);
    expect(jk.summary).toContain('1 in flight');
    expect(jk.summary).toContain('1 idle');
    const other = story.find((p) => p.name === 'External Agents')!;
    expect(other.inFlight.find((l) => l.id === 'o')?.state).toBe('idle');
    expect([...other.inFlight, ...other.done].some((l) => l.id === 'gone')).toBe(false);
  });

  it('keeps a chat listed while its engine is open on its machine', () => {
    const chat = (id: string, updatedAt = iso(NOW - DONE_FADE_MS - 60_000)): ChatSession =>
      ({ id, sid: `c${id}`, backend: 'agent', agent: 'claude', worker_id: 'w1', status: 'idle', title: `Chat ${id}`, created_at: iso(NOW - 3600_000), updated_at: updatedAt }) as ChatSession;
    const workers = [worker('w1', 'desk', { metrics: { cpu_percent: 1, mem_used_mb: 1, mem_total_mb: 2, loadavg: 0, open_chats: ['open'] } }), worker('w2', 'mini-pc')];
    const story = storyFor([], [], [chat('open'), chat('closed'), chat('just-closed', iso(NOW - 5_000))], workers);
    const lines = story.flatMap((p) => [...p.inFlight, ...p.done]);
    expect(lines.find((l) => l.id === 'open')?.state).toBe('idle');
    expect(lines.some((l) => l.id === 'closed')).toBe(false);
    // A chat whose engine just closed leaves Queue immediately (belongs in History, not fading done).
    expect(lines.some((l) => l.id === 'just-closed')).toBe(false);
    expect(story[0].bar.done).toBe(0);
  });

  it('holds the done checkmark and settlement text for 1 minute before fading out to idle', () => {
    const turnEndedAt = NOW - 20_000;
    const settlement = 'All 14 unit tests pass and the cache eviction path is verified.';
    const chat: ChatSession = {
      id: 'c1',
      sid: 'c1',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      project_id: 'p1',
      status: 'done',
      title: 'Fix cache eviction',
      created_at: iso(NOW - 3600_000),
      updated_at: iso(turnEndedAt),
    } as ChatSession;
    const workers = [worker('w1', 'desk', { metrics: { cpu_percent: 5, mem_used_mb: 1, mem_total_mb: 2, loadavg: 0, open_chats: ['c1'] } })];
    const doneAct: SessionActivity = {
      chat_id: 'c1',
      state: 'done',
      settlement,
      source: 'stream',
      since: iso(turnEndedAt),
      at: iso(turnEndedAt),
    };

    // During the 1-minute hold: green done checkmark, settlement preview, wrapped multiline tooltip, counted as idle (not in flight).
    const holdStory = storyFor([task('busy', 'running')], [act('busy', 'working'), doneAct], [chat], workers, turnEndedAt + 20_000);
    const holdProj = holdStory[0];
    const holdLine = holdProj.inFlight.find((l) => l.id === 'c1')!;
    expect(holdLine.state).toBe('done');
    expect(holdLine.doneFading).toBe(false);
    expect(holdLine.settled).toBe(true);
    expect(holdLine.now).toBe(`Done · ${settlement}`);
    expect(holdLine.nowTitle).toBe(settlement);
    expect(holdLine.nowTooltipTitle).toBe('Done');
    expect(holdLine.nowWrap).toBe(true);
    expect(holdLine.doneUntil).toBe(turnEndedAt + DONE_HOLD_MS);
    expect(nextStoryTransitionAt(holdStory)).toBe(turnEndedAt + DONE_HOLD_MS);
    expect(holdProj.bar.running).toBe(1);
    expect(holdProj.summary).toContain('1 in flight');
    expect(holdProj.summary).toContain('1 idle');

    // At 60 s: checkmark and settlement text enter the brief fade-out phase.
    const fadeStory = storyFor([], [doneAct], [chat], workers, turnEndedAt + DONE_HOLD_MS);
    const fadeLine = fadeStory[0].inFlight[0];
    expect(fadeLine.state).toBe('done');
    expect(fadeLine.doneFading).toBe(true);
    expect(fadeLine.doneUntil).toBe(turnEndedAt + DONE_HOLD_MS + DONE_FADE_OUT_MS);
    expect(nextStoryTransitionAt(fadeStory)).toBe(turnEndedAt + DONE_HOLD_MS + DONE_FADE_OUT_MS);

    // After fade-out completes: replaced with the idle look and no settlement tooltip.
    const idleStory = storyFor([], [doneAct], [chat], workers, turnEndedAt + DONE_HOLD_MS + DONE_FADE_OUT_MS);
    const idleLine = idleStory[0].inFlight[0];
    expect(idleLine.state).toBe('idle');
    expect(idleLine.doneFading).toBe(false);
    expect(idleLine.now).toBe('idle · last turn 1m ago');
    expect(idleLine.nowTitle).toBeUndefined();
    expect(idleLine.nowTooltipTitle).toBeUndefined();
    expect(nextStoryTransitionAt(idleStory)).toBeNull();
  });

  it('skips the 1-minute done hold for freshly started Ready chats and accounts for worker clock skew', () => {
    const readyChat: ChatSession = {
      id: 'c-ready',
      sid: 'cr',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      project_id: 'p1',
      status: 'idle',
      title: 'Brand new chat',
      created_at: iso(NOW - 5_000),
      updated_at: iso(NOW - 5_000),
    } as ChatSession;
    const skewedChat: ChatSession = {
      id: 'c-skew',
      sid: 'cs',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      project_id: 'p1',
      status: 'done',
      title: 'Skewed worker chat',
      created_at: iso(NOW - 3600_000),
      updated_at: iso(NOW - 5_000),
    } as ChatSession;
    // Worker clock is 90 s slow: worker-stamped since is NOW - 95_000 even though turn ended 5 s ago.
    const workers = [
      worker('w1', 'desk', {
        clock_skew_ms: -90_000,
        metrics: { cpu_percent: 1, mem_used_mb: 1, mem_total_mb: 2, loadavg: 0, open_chats: ['c-ready', 'c-skew'] },
      }),
    ];
    const acts: SessionActivity[] = [
      { chat_id: 'c-ready', state: 'done', label: 'Ready', source: 'stream', since: iso(NOW - 5_000), at: iso(NOW - 5_000) },
      { chat_id: 'c-skew', state: 'done', settlement: 'Done on slow clock.', source: 'stream', since: iso(NOW - 95_000), at: iso(NOW - 95_000) },
    ];
    const story = storyFor([], acts, [readyChat, skewedChat], workers, NOW);
    const lines = story[0].inFlight;
    expect(lines.find((l) => l.id === 'c-ready')?.state).toBe('idle');
    expect(lines.find((l) => l.id === 'c-ready')?.now).toBe('ready');
    expect(lines.find((l) => l.id === 'c-skew')?.state).toBe('done');
  });

  it('titles fresh external and Syre sessions as italic "New session", "New session 2", "New session 3" and drops dormant chats', () => {
    const extFresh = task('ext-1', 'idle', {
      sid: 'TS9WHX',
      origin: 'external',
      project_id: '',
      title: '',
      prompt: '',
      agent: 'agy',
      created_at: iso(NOW - 30_000),
    });
    const readyStandalone: ChatSession = {
      id: 'c-new-1',
      sid: 'cn1',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      project_id: 'p1',
      status: 'ready',
      title: 'New session',
      title_source: 'default',
      created_at: iso(NOW - 20_000),
      updated_at: iso(NOW - 20_000),
    } as ChatSession;
    const readyOrch: ChatSession = {
      id: 'c-new-2',
      sid: 'cn2',
      backend: 'agent',
      agent: 'agy',
      worker_id: 'w1',
      project_id: 'p1',
      fleet_tools: true,
      status: 'ready',
      title: '',
      title_source: 'default',
      created_at: iso(NOW - 10_000),
      updated_at: iso(NOW - 10_000),
    } as ChatSession;
    const dormantOld: ChatSession = {
      id: 'c-old',
      sid: 'co1',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      project_id: 'p1',
      status: 'dormant',
      title: 'Cleared session',
      title_source: 'prompt',
      created_at: iso(NOW - 60_000),
      updated_at: iso(NOW - 20_000),
    } as ChatSession;
    const workers = [
      worker('w1', 'desk', {
        metrics: { cpu_percent: 1, mem_used_mb: 1, mem_total_mb: 2, loadavg: 0, open_chats: ['c-old'] },
      }),
    ];
    const acts: SessionActivity[] = [
      { task_id: 'ext-1', state: 'done', label: 'Ready', source: 'passive', since: iso(NOW - 5_000), at: iso(NOW - 5_000) },
    ];
    const story = storyFor([extFresh], acts, [readyStandalone, readyOrch, dormantOld], workers, NOW);
    const allLines = story.flatMap((g) => g.inFlight);

    // Detached dormant chat is removed from Work Queue immediately even if open_chats hasn't refreshed yet.
    expect(allLines.find((l) => l.id === 'c-old')).toBeUndefined();

    // Fresh external CLI session and fresh Syre chats behave identically and number in creation order.
    const extLine = allLines.find((l) => l.id === 'ext-1')!;
    const c1Line = allLines.find((l) => l.id === 'c-new-1')!;
    const c2Line = allLines.find((l) => l.id === 'c-new-2')!;
    expect(extLine.title).toBe('New session');
    expect(extLine.untitled).toBe(true);
    expect(extLine.state).toBe('idle');
    expect(extLine.now).toBe('ready');
    expect(c1Line.title).toBe('New session 2');
    expect(c1Line.untitled).toBe(true);
    expect(c1Line.state).toBe('idle');
    expect(c1Line.now).toBe('ready');
    expect(c2Line.title).toBe('New session 3');
    expect(c2Line.untitled).toBe(true);
    expect(c2Line.state).toBe('idle');
    expect(c2Line.now).toBe('ready');
  });

  it('holds terminated done tasks at full opacity for 1 minute with settlement fallback from Task.summary', () => {
    const t = task('d1', 'completed', {
      completed_at: iso(NOW - 15_000),
      summary: 'Inspected files.\n\nDeployed the fix and verified **zero** regressions.',
    });
    const story = storyFor([t], [], [], undefined, NOW);
    const line = story[0].done[0];
    expect(line.state).toBe('done');
    expect(line.opacity).toBe(1);
    expect(line.now).toBe('Done · Deployed the fix and verified zero regressions.');
    expect(line.nowTitle).toBe('Deployed the fix and verified zero regressions.');
    expect(line.nowTooltipTitle).toBe('Done');
    expect(extractLastParagraph('Intro.\n\nFinal note.\n\n```\ncode\n```')).toBe('Final note.');
  });
});

describe('queue machine view (SYR-HQ2YG)', () => {
  const ids = (ls: { key: string }[]) => ls.map((l) => l.key).sort();

  it('regroups the project story by machine and lists the same items', () => {
    const tasks = [
      task('a', 'running'),
      task('b', 'running', { worker_id: 'w2' }),
      task('c', 'waiting_input'),
      task('q1', 'queued', { worker_id: '' }),
      task('d', 'completed', { completed_at: iso(NOW - 60_000) }),
      task('o', 'running', { origin: 'external', project_id: '', workdir: '/tmp/scratch' }),
      task('sh', 'running', { agent: 'shell', session_kind: 'terminal', project_id: '', prompt: '', worker_id: 'w2' }),
    ];
    const { projects, machines } = machineStoryFor(tasks, [act('a', 'working'), act('b', 'speaking'), act('o', 'working', { coarse: true, source: 'hook' })]);
    const all = (gs: { inFlight: { key: string }[]; queued: { key: string }[]; done: { key: string }[] }[]) => gs.flatMap((g) => [...g.inFlight, ...g.queued, ...g.done]);
    expect(ids(all(machines))).toEqual(ids(all(projects)));
    expect(machines.map((m) => m.name)).toEqual(['desk', 'mini-pc', 'No machine yet']);
    const desk = machines[0];
    expect(desk.status).toBe('online');
    expect(desk.machine?.load).toBe(0.58);
    // a, c and the observed session o (a worker-less task defaults to w1) sit under desk; done 'd' too.
    expect(desk.inFlight.map((l) => l.id).sort()).toEqual(['a', 'c', 'o']);
    expect(desk.done.map((l) => l.id)).toEqual(['d']);
    expect(desk.summary).toBe('3 in flight · 1 needs you · 1 done today');
  });

  it('puts unplaced work in a last "No machine yet" group', () => {
    const { machines } = machineStoryFor([task('a', 'running'), task('q1', 'queued', { worker_id: '' }), task('q2', 'queued', { worker_id: '' })], [act('a', 'working')]);
    const last = machines[machines.length - 1];
    expect(last.key).toBe(UNASSIGNED_KEY);
    expect(last.name).toBe('No machine yet');
    expect(last.status).toBe('none');
    expect(last.machine).toBeNull();
    expect(last.queued.map((l) => l.id)).toEqual(['q1', 'q2']);
    expect(last.summary).toBe('2 queued');
    expect(queuedLabel(last)).toBe('2 queued · next: Task q1');
  });

  it('puts observed sessions under their machine and excludes manual terminals', () => {
    const tasks = [
      task('o', 'running', { origin: 'external', project_id: '', workdir: '/tmp/scratch', worker_id: 'w2' }),
      task('sh', 'running', { agent: 'shell', session_kind: 'terminal', project_id: '', prompt: '', worker_id: 'w2' }),
      task('a', 'running'),
    ];
    const { machines } = machineStoryFor(tasks, [act('o', 'working', { coarse: true }), act('a', 'working')]);
    expect(machines.map((m) => m.name)).toEqual(['desk', 'mini-pc']);
    const mini = machines[1];
    expect(mini.inFlight.map((l) => l.id)).toEqual(['o']);
    expect(mini.inFlight.every((l) => l.project === 'External Agents')).toBe(true);
    expect(machines[0].inFlight[0].project).toBe('JumpKick');
    expect(mini.bar.running).toBe(1);
  });

  it('shows an offline machine as offline with no load', () => {
    const { machines } = machineStoryFor([task('b', 'running', { worker_id: 'w2' })], [], [worker('w1', 'desk'), worker('w2', 'mini-pc', { status: 'offline' })]);
    expect(machines[0].status).toBe('offline');
    expect(machines[0].machine?.load).toBeNull();
  });

  it('marks a machine the hub no longer reports', () => {
    const projects = storyFor([task('a', 'running')], [act('a', 'working')]);
    const [m] = buildMachineStory(projects, { workers: {}, load: {} });
    expect(m.status).toBe('unreported');
    expect(m.name).toBe('Unknown machine');
    expect(m.inFlight.map((l) => l.id)).toEqual(['a']);
  });
});

describe('fleet machine rows', () => {
  it('lists each machine with its sessions, active count, next queued and badge', () => {
    const workers = [
      worker('w1', 'desk', { admission: { state: 'accepting', effective_max: 3 }, metrics: { cpu_percent: 45.2, mem_used_mb: 7000, mem_total_mb: 10000, loadavg: 3.24 } }),
      worker('w2', 'mac', { status: 'offline' }),
    ];
    const tasks = [task('a', 'running'), task('q', 'queued')];
    const groups = groupWork({ projects: [project], repos: [], tasks, chats: [], activityOf: () => undefined });
    const items = buildWorkItems({ tasks, chats: [], workers: { w1: workers[0], w2: workers[1] }, projects: [project], repos: [], questions: [], holds: [], interactive: () => false, reviewed: {}, now: NOW });
    const rows = machineRows({ workers, tasks, groups, items: Object.fromEntries(items.map((i) => [i.id, i])), allItems: items, load: {}, now: NOW, directives: [] });
    expect(rows[0]).toMatchObject({ badge: 'OK', running: 1, free: 2, next: 'Task q', usage: 'cpu 45% · mem 70% · load avg 3.2' });
    expect(rows[0].sessions.map((s) => [s.title, s.project, s.state])).toEqual([['Task a', 'JumpKick', 'thinking']]);
    expect(rows[1]).toMatchObject({ badge: 'OFFLINE', free: 0, usage: '', loadText: 'no load data while offline' });
    // FULL comes from the hub's admission state.
    expect(machineBadge(worker('x', 'x'), 1)).toBe('OK');
    expect(machineBadge(worker('x', 'x'), 0)).toBe('IDLE');
    expect(machineBadge(worker('x', 'x'), 0, 2)).toBe('OBSERVED');
    expect(machineBadge(worker('x', 'x', { admission: { state: 'full', effective_max: 4 } }), 4)).toBe('FULL');
    expect(machineBadge(worker('x', 'x', { drained: true }), 0)).toBe('DRAINING');
    expect(machineBadge(worker('x', 'x', { status: 'offline', reconnecting_after_sleep: true }), 0)).toBe('RECONNECTING');

    // A machine with only external observed agents shows OBSERVED rather than IDLE.
    const extWorker = worker('w-ext', 'daybreak', {
      metrics: {
        cpu_percent: 38,
        mem_used_mb: 19000,
        mem_total_mb: 32000,
        loadavg: 0,
        load: {
          at: iso(NOW),
          agent_cpu_percent: 120,
          other_cpu_percent: 140,
          agent_rss_mb: 1600,
          other_rss_mb: 16000,
          sessions: [
            { external_id: 'ext-1', cpu_percent: 110, rss_mb: 800, peak_rss_mb: 1000, procs: 12 },
            { external_id: 'ext-2', cpu_percent: 10, rss_mb: 300, peak_rss_mb: 300, procs: 1 },
          ],
        },
      },
    });
    const extRows = machineRows({ workers: [extWorker], tasks: [], groups: [], items: {}, allItems: [], load: {}, now: NOW, directives: [] });
    expect(extRows[0]).toMatchObject({ badge: 'OBSERVED', running: 0, observed: 2 });
  });

  it('says how far a machine clock is off the hub, and warns only past the threshold', () => {
    expect(clockSkewText(-114_000)).toBe('1m 54s slow');
    expect(clockSkewText(600_000)).toBe('10m fast');
    expect(clockSkewText(12_000)).toBe('12s fast');
    expect(clockSkewText(300)).toBe('in sync with the hub');
    expect(clockSkewNote(worker('x', 'x', { clock_skew_ms: -114_000, clock_skew_warn: true }))).toBe('clock 1m 54s slow: fix its time sync');
    expect(clockSkewNote(worker('x', 'x', { clock_skew_ms: 12_000 }))).toBeUndefined();
    expect(clockSkewNote(worker('x', 'x'))).toBeUndefined();
  });

  it('badges a machine with each active directive and hides one whose until has passed', () => {
    const until = new Date(NOW + 3 * 3600_000);
    const hh = String(until.getHours()).padStart(2, '0');
    const mm = String(until.getMinutes()).padStart(2, '0');
    const pause: PolicyDirective = { id: '1', sid: 'drpause', kind: 'machine.pause', target: 'w1', until: until.toISOString(), created_at: iso(NOW) };
    const throttle: PolicyDirective = { id: '2', sid: 'drthr', kind: 'machine.throttle', target: 'w1', params: { max_concurrency: 1 }, created_at: iso(NOW) };
    const past: PolicyDirective = { id: '3', sid: 'drold', kind: 'machine.drain', target: 'w1', until: iso(NOW - 1000), created_at: iso(NOW) };
    const ended: PolicyDirective = { id: '4', sid: 'drend', kind: 'machine.pause', target: 'w1', ended_at: iso(NOW), created_at: iso(NOW) };
    const other: PolicyDirective = { id: '5', sid: 'drelse', kind: 'machine.drain', target: 'w9', created_at: iso(NOW) };
    expect(directiveBadgeText(pause)).toBe(`paused until ${hh}:${mm}`);
    expect(directiveBadgeText(throttle)).toBe('throttled max 1');
    expect(directiveBadgeText({ ...other, kind: 'machine.drain' })).toBe('drained');
    expect(directiveBadgeText({ ...other, kind: 'machine.guardrails', params: { guardrails: 'adaptive_strict' } })).toBe('guardrails strict');
    expect(directiveBadgeText({ ...other, kind: 'machine.guardrails', params: { guardrails: 'passthrough' } })).toBe('guardrails passthrough');
    const workers = [worker('w1', 'desk')];
    const rows = machineRows({ workers, tasks: [], groups: [], items: {}, allItems: [], load: {}, now: NOW, directives: [pause, throttle, past, ended, other] });
    expect(rows[0].directiveBadges.map((b) => b.text)).toEqual([`paused until ${hh}:${mm}`, 'throttled max 1']);
  });

  it('shows a provider disable on machines that have the agent, and next to the account', () => {
    const until = new Date(NOW + 3 * 3600_000);
    const hh = String(until.getHours()).padStart(2, '0');
    const mm = String(until.getMinutes()).padStart(2, '0');
    const disable: PolicyDirective = {
      id: 'p', sid: 'drp', kind: 'provider.disable', target: 'codex', until: until.toISOString(),
      params: { fallback: 'claude', scope: 'agent' }, created_at: iso(NOW),
    };
    const acct: PolicyDirective = {
      id: 'a', sid: 'dra', kind: 'provider.disable', target: 'claude2', until: until.toISOString(),
      params: { scope: 'account', fallback: 'grok' }, created_at: iso(NOW),
    };
    // The day and clock follow the locale, with the day unless it's today (SYR-H7Z9S).
    const when = formatResetTime(until.toISOString(), new Date(NOW));
    expect(when).not.toBe(`${hh}:${mm}`);
    const agentLine = `Codex disabled until ${when} → fallback Claude`;
    const accountLine = `Account claude2 disabled until ${when} → fallback Grok`;
    expect(providerDirectiveText(disable, NOW)).toBe(agentLine);
    expect(providerDirectiveText(acct, NOW)).toBe(accountLine);
    expect(providerDirectiveTooltip({ ...disable, reason: 'seven-day usage window exhausted' }, NOW)).toBe(
      `${agentLine} · seven-day usage window exhausted`,
    );
    // Two days ahead, the line names the day.
    const later = { ...disable, until: new Date(NOW + 50 * 3600_000).toISOString() };
    expect(providerDirectiveText(later, NOW)).toMatch(/^Codex disabled until \w{3} /);
    const rows = machineRows({ workers: [worker('w1', 'desk')], tasks: [], groups: [], items: {}, allItems: [], load: {}, now: NOW, directives: [disable, acct] });
    expect(rows[0].directiveBadges.map((b) => b.text)).toEqual([agentLine]);
    expect(accountProviderNote('claude2', 'claude', [disable, acct], NOW)).toBe(accountLine);
    expect(accountProviderNote('other', 'codex', [disable], NOW)).toBe(agentLine);
    expect(accountProviderNote('claude', 'claude', [disable], NOW)).toBe('');
  });

  it('says what the outbound spool does when it matters', () => {
    const spool = { bytes: 3 * 1048576, budget_bytes: 256 * 1048576, records: 0, last_seq: 10, acked_seq: 10 };
    expect(spoolNote(worker('x', 'x'), NOW)).toBeUndefined();
    expect(spoolNote(worker('x', 'x', { spool }), NOW)).toBeUndefined();
    expect(spoolNote(worker('x', 'x', { spool: { ...spool, replaying: true, replay_sent: 40, replay_total: 120 } }), NOW)).toBe('replaying 40 of 120 records from the outage');
    expect(spoolNote(worker('x', 'x', { spool: { ...spool, records: 7, oldest_unsent_at: iso(NOW - 600_000) } }), NOW)).toBe('7 records waiting to be sent (oldest 10 min) · 3.0 MB');
    expect(spoolNote(worker('x', 'x', { spool: { ...spool, full: true, full_reason: 'over 256 MB' } }), NOW)).toContain('spool full (over 256 MB)');
    expect(spoolSummary(worker('x', 'x', { spool: { ...spool, records: 2, oldest_unsent_at: iso(NOW - 5000) } }), NOW)).toBe(
      '3.0 MB of 256.0 MB · 2 records not yet acknowledged · oldest unsent 5 s ago',
    );
  });

  it('spells out shells and sub-agents, and keeps a finished session while its shells run', () => {
    const workers = [worker('w1', 'desk')];
    const tasks = [task('a', 'running'), task('d', 'completed', { completed_at: iso(NOW - 3600_000) }), task('e', 'completed', { completed_at: iso(NOW - 3600_000) })];
    const shells = [
      { id: 'pid:41', kind: 'shell' as const, pid: 41, command: 'npm run dev', started_at: iso(NOW - 720_000), proc_started_at: iso(NOW - 720_000), since: iso(NOW - 600_000), state: 'idle' as const },
      { id: 'pid:42', kind: 'shell' as const, pid: 42, command: 'go test ./internal/cache/...', started_at: iso(NOW - 41_000), proc_started_at: iso(NOW - 41_000), since: iso(NOW - 41_000), state: 'running' as const },
    ];
    const acts: Record<string, SessionActivity> = {
      'task:a': act('a', 'working', {
        waiting: true,
        nodes: [
          ...shells,
          { id: 's1', kind: 'subagent', title: 'S3 client tests', state: 'working', label: 'Run: go test', started_at: iso(NOW - 120_000), since: iso(NOW - 120_000) },
        ],
      }),
      'task:d': act('d', 'done', { nodes: [{ ...shells[0], dangling: true }] }),
      'task:e': act('e', 'done'),
    };
    const groups = groupWork({ projects: [project], repos: [], tasks, chats: [], activityOf: (k) => acts[k] });
    const items = buildWorkItems({ tasks, chats: [], workers: { w1: workers[0] }, projects: [project], repos: [], questions: [], holds: [], interactive: () => false, reviewed: {}, now: NOW });
    const rows = machineRows({ workers, tasks, groups, items: Object.fromEntries(items.map((i) => [i.id, i])), allItems: items, load: {}, now: NOW, directives: [] });
    const byId = Object.fromEntries(rows[0].sessions.map((s) => [s.id, s]));
    // The finished task with a shell left running stays (to clean it up); the other goes.
    expect(Object.keys(byId).sort()).toEqual(['a', 'd']);
    const a = byId['a'];
    expect(a.state).toBe('waiting');
    expect(shellChip(a.detail, a.done)).toBe('❯ 2 shells · 1 busy');
    expect(subagentChip(a.detail)).toBe('◉ 1 agent');
    expect(subagentText(a.subagents[0])).toBe('S3 client tests · Run: go test');
    expect(shellRows(a.shellList, NOW).map((r) => [r.pid, r.text, r.age])).toEqual([
      [41, 'npm run dev', 'idle'],
      [42, 'go test ./internal/cache/...', '41s'],
    ]);
    const d = byId['d'];
    expect(shellChip(d.detail, d.done)).toBe('❯ 1 shell left running');
    expect(askAvailability(d)).toMatchObject({ ok: false });
    expect(askAvailability(a)).toMatchObject({ ok: true });
    expect(askAvailability({ kind: 'chat', done: true, state: 'done' })).toMatchObject({ ok: true });
  });

  it('describes load with the dominant cause first', () => {
    const w = worker('w1', 'mac');
    expect(loadText(w, { score: 0.88, raw: 0.9, level: 'heavy', cause: 'cpu', components: { cpu: 0.88, mem: 0.71, disk: 0.1 }, updated_at: '' })).toBe('heavy 88% · cpu 88% · mem 71%');
    expect(loadText(w, undefined)).toBe('no load data yet');
  });

  it('builds the load strip from history with no-data gaps', () => {
    const h: LoadHistory = {
      range: '12h',
      start: iso(NOW - 12 * 3600_000),
      end: iso(NOW),
      step_seconds: 900,
      workers: [{ worker_id: 'w1', samples: [null, { score: 0.2, max: 0.3, cause: 'cpu' }, { score: 0.8, max: 0.91, cause: 'gpu' }, null] }],
    };
    const cells = loadStrip(h, 'w1', 4);
    expect(cells.map((c) => c.color === null)).toEqual([true, false, false, true]);
    expect(describeStrip('desk', cells, '12 hours')).toBe('desk load over the last 12 hours: mostly light, peak heavy 91% (gpu); no data for 50% of it');
    expect(loadStrip(null, 'w1', 3).every((c) => c.color === null)).toBe(true);
    expect(describeStrip('desk', loadStrip(null, 'w1', 3), '12 hours')).toBe('desk: no load history for the last 12 hours');
  });

  it('sizes the load strip to the points the hub returned (hourly ranges have fewer)', () => {
    const h: LoadHistory = {
      range: '24h',
      start: iso(NOW - 24 * 3600_000),
      end: iso(NOW),
      step_seconds: 3600,
      tier: 'hourly',
      workers: [{ worker_id: 'w1', samples: Array.from({ length: 24 }, () => null) }],
    };
    expect(loadStrip(h, 'w1').length).toBe(24);
    expect(loadStrip(h, 'not-in-history').length).toBe(24);
  });

  it('explains why queued work waits', () => {
    const workers = [worker('w1', 'mac', { admission: { state: 'accepting', effective_max: 1 } }), worker('w2', 'desk', { drained: true }), worker('w3', 'wsl', { agents: ['codex'] })];
    const tasks = [task('r', 'running'), task('q', 'queued', { worker_id: '' }), task('p', 'queued', { worker_id: 'w1' })];
    const q = queueReasons(tasks, workers, (t) => t.title ?? '');
    expect(q.map((e) => e.sid)).toEqual(['tq', 'tp']);
    expect(q[0].reasons.map((r) => r.text)).toEqual(['mac FULL (1/1)', 'desk draining', 'wsl ✗ no claude']);
    expect(q[1].reasons.map((r) => r.text)).toEqual(['mac FULL (1/1)']);
  });
});

describe('machine transport', () => {
  it('labels how each machine reaches the hub', () => {
    expect(transportLabel(worker('a', 'box', { transport: 'ssh', ssh_target: 'me@box' }))).toBe('ssh');
    expect(transportLabel(worker('b', 'hub', { transport: 'local' }))).toBe('local');
    expect(transportLabel(worker('c', 'far', { transport: 'outbound' }))).toBe('outbound');
    expect(transportLabel(worker('d', 'old'))).toBe('outbound');
    expect(transportIcon(worker('a', 'box', { transport: 'ssh' }))).toBe('key');
    expect(transportIcon(worker('b', 'hub', { transport: 'local' }))).toBe('monitor');
    expect(transportIcon(worker('c', 'far'))).toBe('globe');
    expect(transportHint(worker('a', 'box', { transport: 'ssh', ssh_target: 'me@box' }))).toContain('over SSH (me@box)');
    expect(transportHint(worker('c', 'far', { transport: 'outbound' }))).toContain('machine credential');
  });
});

describe('machine restart state', () => {
  it('says when the hub restarts a daemon that died, and when a host is unreachable', () => {
    const next = iso(NOW + 5 * 60_000);
    const down = worker('a', 'box', { status: 'offline', transport: 'ssh', restart: { state: 'down', attempt: 3, next_at: next, error: 'syred is not running here', since: iso(NOW - 600_000) } });
    expect(offlineText(down, NOW)).toBe('syred down — restarting (attempt 3, next in 5m): syred is not running here');
    // The last start's error wins over the attach error.
    expect(offlineText({ ...down, launch_state: 'failed', launch_error: '[configuring_service] syred install failed' }, NOW)).toBe(
      'syred down — restarting (attempt 3, next in 5m): [configuring_service] syred install failed',
    );
    expect(offlineText({ ...down, launch_state: 'starting' }, NOW)).toBe('syred down — restarting (attempt 3)…');
    expect(offlineText(down, NOW + 6 * 60_000)).toBe('syred down — restarting (attempt 3, next soon): syred is not running here');
    expect(offlineText(worker('b', 'box', { status: 'offline', restart: { state: 'down', error: 'gone', since: iso(NOW) } }), NOW)).toBe('syred down: gone');
    expect(offlineText(worker('c', 'far', { status: 'offline', restart: { state: 'unreachable', error: 'ssh: connect to host far port 22: Connection refused', since: iso(NOW) } }), NOW)).toBe(
      'unreachable over SSH — re-dialing: ssh: connect to host far port 22: Connection refused',
    );
    expect(offlineText(worker('c2', 'far', { status: 'offline', restart: { state: 'in_use', error: 'syred is already in use by another hub (hub-1)', since: iso(NOW) } }), NOW)).toBe(
      'syred is already in use by another hub (hub-1)',
    );
    expect(offlineText(worker('d', 'x', { status: 'offline', launch_state: 'starting' }), NOW)).toBe('starting syred…');
    expect(offlineText(worker('e', 'x', { status: 'offline' }), NOW)).toBe('offline: not reporting');
  });
});

describe('windows start mode', () => {
  const win = (start_mode?: 'background_task' | 'service' | 'user_session', over: Partial<Worker> = {}) =>
    worker('w', 'minipc', { os: 'windows', ssh_target: 'bryan@minipc', facts: { start_mode } as Worker['facts'], ...over });
  it('says when syred starts and what to do for headless use', () => {
    expect(windowsStartText(win('background_task'))).toContain('whether or not anyone is signed in');
    expect(windowsStartText(win('service'))).toContain('Windows service');
    const logon = windowsStartText(win('user_session'));
    expect(logon).toContain('starts only when bryan signs in');
    expect(logon).toContain('administrator');
    expect(logon).toContain('syred install --service');
    expect(windowsStartText(win(undefined))).toBe('');
    expect(windowsStartText(worker('l', 'linux'))).toBe('');
  });
  it('explains an offline logon-task machine instead of restarting blindly', () => {
    expect(offlineText(win('user_session', { status: 'offline' }), NOW)).toContain('starts only when bryan signs in');
    const down = win('user_session', { status: 'offline', restart: { state: 'down', attempt: 2, error: 'syred is not running here', since: iso(NOW) } });
    expect(offlineText(down, NOW)).toMatch(/^syred down: syred is not running here\. Windows: syred starts only when bryan signs in/);
    expect(offlineText(win('background_task', { status: 'offline' }), NOW)).toBe('offline: not reporting');
  });
});

describe('machine roles (SYR-FSQP8)', () => {
  it('defaults to dedicated and badges the others', () => {
    expect(machineRole({})).toBe('dedicated');
    expect(machineRole({ policy: { role: '' } })).toBe('dedicated');
    expect(machineRole({ policy: { role: 'interactive' } })).toBe('interactive');
    expect(roleBadge({ policy: { role: 'dedicated' } })).toBeNull();
    expect(roleBadge({ policy: { role: 'interactive' } })).toBe('INTERACTIVE');
    expect(roleBadge({ policy: { role: 'control_only' } })).toBe('CONTROL ONLY');
    expect(machineRole({ policy: { role: 'serving' } })).toBe('serving');
    expect(roleBadge({ policy: { role: 'serving' } })).toBe('SERVING');
  });
});

describe('queue row marks (SYR-YCT3G)', () => {
  it('maps a machine’s OS to its mark', async () => {
    const { osMarkIcon } = await import('../shared/spinner-logic');
    expect(['darwin', 'windows', 'linux', 'freebsd', undefined].map(osMarkIcon)).toEqual(['os-darwin', 'os-windows', 'os-linux', '', '']);
  });

  it('shows the OS mark instead of the initials when asked, on the same load fill', () => {
    const fixture = TestBed.createComponent(ActivitySpinnerComponent);
    fixture.componentRef.setInput('state', 'working');
    fixture.componentRef.setInput('machines', [{ name: 'BocaMacMini', load: 0.4, os: 'darwin' }]);
    fixture.detectChanges();
    const avatar = () => (fixture.nativeElement as HTMLElement).querySelector('.sy-sp-avatar')!;
    expect(avatar().textContent?.trim()).toMatch(/^[a-z]{2}$/);
    fixture.componentRef.setInput('osMark', true);
    fixture.detectChanges();
    expect(avatar().querySelector('.sy-sp-os')).not.toBeNull();
    expect(avatar().textContent?.trim()).toBe('');
    expect((avatar() as HTMLElement).style.background).not.toBe('');
  });
});

describe('Fleet machine avatar OS mark', () => {
  it('shows the OS mark instead of the initials when asked, falling back to initials for an unknown OS', () => {
    const fixture = TestBed.createComponent(LoadAvatarComponent);
    fixture.componentRef.setInput('machine', { name: 'BocaMacMini', load: 0.4, os: 'darwin' });
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent?.trim()).toMatch(/^[a-z]{2}$/i);
    fixture.componentRef.setInput('osMark', true);
    fixture.detectChanges();
    expect(el.querySelector('.sy-ha-os')).not.toBeNull();
    expect(el.textContent?.trim()).toBe('');
    fixture.componentRef.setInput('machine', { name: 'BocaMacMini', load: 0.4, os: 'plan9' });
    fixture.detectChanges();
    expect(el.querySelector('.sy-ha-os')).toBeNull();
    expect(el.textContent?.trim()).toMatch(/^[a-z]{2}$/i);
  });
});

describe('nested child sessions (SYR-J8JNK)', () => {
  it('nests child tasks under their parent in Project and Machine views, and never shows one whose parent is unknown at the top', () => {
    const err = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const tasks = [
      task('parent', 'running', { origin: 'external', project_id: '', agent: 'claude', title: 'Maven Central 429 fallback', workdir: '/srv/app' }),
      task('child-grok', 'running', {
        origin: 'external',
        project_id: '',
        agent: 'grok',
        title: 'Audit mirror URLs',
        parent_task_id: 'parent',
        workdir: '/srv/app',
      }),
      task('orphan-child', 'running', {
        origin: 'external',
        project_id: '',
        agent: 'codex',
        title: 'Detached child',
        parent_task_id: 'missing-parent',
        workdir: '/srv/app',
      }),
    ];
    const activities = [
      act('parent', 'working', { coarse: true, source: 'passive', label: 'running jt.sh' }),
      act('child-grok', 'thinking', { coarse: true, source: 'passive' }),
      act('orphan-child', 'working', { coarse: true, source: 'passive' }),
    ];

    const projStory = storyFor(tasks, activities);
    expect(projStory.length).toBe(1);
    expect(new Set(projStory[0].inFlight.map((l) => l.id))).toEqual(new Set(['parent']));
    const parentLine = projStory[0].inFlight.find((l) => l.id === 'parent')!;
    expect(parentLine.children?.map((c) => ({ id: c.id, agent: c.agent, state: c.state }))).toEqual([
      { id: 'child-grok', agent: 'grok', state: 'thinking' },
    ]);

    const machStory = buildMachineStory(projStory, {
      workers: { w1: { id: 'w1', name: 'bocabox', status: 'online', os: 'linux' } as never },
      load: {},
    });
    expect(machStory.length).toBe(1);
    expect(new Set(machStory[0].inFlight.map((l) => l.id))).toEqual(new Set(['parent']));
    expect(machStory[0].inFlight.find((l) => l.id === 'parent')!.children?.map((c) => c.id)).toEqual(['child-grok']);
  });

  it('nests cross-project parent and child under the same machine in Machine view', () => {
    const tasks = [
      task('p-proj', 'running', { origin: 'external', project_id: 'p1', agent: 'claude', title: 'Main work' }),
      task('c-other', 'running', {
        origin: 'external',
        project_id: '',
        agent: 'grok',
        title: 'Sub research',
        parent_task_id: 'p-proj',
        workdir: '/tmp/scratch',
      }),
    ];
    const projStory = storyFor(tasks, [act('p-proj', 'working'), act('c-other', 'working')]);
    const machStory = buildMachineStory(projStory, {
      workers: { w1: { id: 'w1', name: 'bocabox', status: 'online', os: 'linux' } as never },
      load: {},
    });
    expect(machStory[0].inFlight.map((l) => l.id)).toEqual(['p-proj']);
    expect(machStory[0].inFlight[0].children?.map((c) => c.id)).toEqual(['c-other']);
  });
});

describe('queue scoreboard (24h sliding window)', () => {
  it('formats relative ages as min ago / hours ago', () => {
    expect(formatRelativeAge(NOW - 20_000, NOW)).toBe('just now');
    expect(formatRelativeAge(NOW - 15 * 60_000, NOW)).toBe('15 min ago');
    expect(formatRelativeAge(NOW - 60 * 60_000, NOW)).toBe('1 hour ago');
    expect(formatRelativeAge(NOW - 13 * 3600_000, NOW)).toBe('13 hours ago');
    expect(formatRelativeAge(NOW - 24 * 3600_000, NOW)).toBe('1 day ago');
  });

  it('tracks 24h sliding window counts without double-counting idle sessions in done and suppresses counts-only headlines', () => {
    const idleChat: ChatSession = {
      id: 'c-idle',
      sid: 'cidl01',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      project_id: 'p1',
      status: 'idle',
      title: 'Open idle chat',
      created_at: iso(NOW - 2 * 3600_000),
      updated_at: iso(NOW - 15 * 60_000),
    } as ChatSession;
    const closedRecentChat: ChatSession = {
      id: 'c-closed-recent',
      sid: 'ccls01',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      project_id: 'p1',
      status: 'done',
      title: 'Closed chat 13h ago',
      created_at: iso(NOW - 14 * 3600_000),
      updated_at: iso(NOW - 13 * 3600_000),
    } as ChatSession;
    const closedOldChat: ChatSession = {
      id: 'c-closed-old',
      sid: 'cold01',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      project_id: 'p1',
      status: 'done',
      title: 'Closed chat 26h ago',
      created_at: iso(NOW - 27 * 3600_000),
      updated_at: iso(NOW - SCOREBOARD_WINDOW_MS - 2 * 3600_000),
    } as ChatSession;
    const doneTask20h = task('t-done-20h', 'completed', { completed_at: iso(NOW - 20 * 3600_000) });
    const doneTask30h = task('t-done-30h', 'completed', { completed_at: iso(NOW - 30 * 3600_000) });

    const workers = [
      worker('w1', 'desk', { metrics: { cpu_percent: 5, mem_used_mb: 1, mem_total_mb: 2, loadavg: 0, open_chats: ['c-idle'] } }),
    ];
    const noHeadlineProj: Project = { id: 'p1', sid: 'p1', name: 'Syre', headline: '' } as Project;
    const wById = Object.fromEntries(workers.map((w) => [w.id, w]));
    const chats = [idleChat, closedRecentChat, closedOldChat];
    const tasks = [doneTask20h, doneTask30h];
    const groups = groupWork({ projects: [noHeadlineProj], repos: [], workers, tasks, chats, activityOf: () => undefined });
    const items = buildWorkItems({ tasks, chats, workers: wById, projects: [noHeadlineProj], repos: [], questions: [], holds: [], interactive: () => false, reviewed: {}, now: NOW });
    const story = buildStory({
      groups,
      items: Object.fromEntries(items.map((i) => [i.id, i])),
      allItems: items,
      workers: wById,
      load: {},
      now: NOW,
      today: NOW - 10 * 3600_000,
    });

    expect(story.length).toBe(1);
    const p = story[0];
    // Counts-only fallback headline ("3 done") is suppressed in Queue.
    expect(p.headline).toBe('');
    // Idle chat is only in idle; done includes the 13h closed chat and 20h task, excluding the >24h items.
    expect(p.counts).toEqual({ needsYou: 0, active: 0, queued: 0, idle: 1, done: 2 });
    expect(p.scoreboard.idle.map((i) => i.id)).toEqual(['c-idle']);
    expect(p.scoreboard.done.map((i) => i.id)).toEqual(['c-closed-recent', 't-done-20h']);

    const machines = buildMachineStory(story, { workers: wById, load: {} });
    expect(machines[0].counts).toEqual({ needsYou: 0, active: 0, queued: 0, idle: 1, done: 2 });
    expect(machines[0].scoreboard.done.map((i) => i.id)).toEqual(['c-closed-recent', 't-done-20h']);
  });
});

describe('queue Up Next conveyor belt & inline pre-flight steering (SYR-0BC4D)', () => {
  it('formats predicted placement and wait/hold badges cleanly', () => {
    expect(
      formatPredictedPlacement({
        predicted_machine: 'daybreak',
        predicted_agent: 'claude',
        predicted_model: 'opus',
        predicted_effort: 'high',
      }),
    ).toBe('daybreak · Claude · opus (high)');
    expect(formatPredictedPlacement({ predicted_machine: 'winbox', predicted_agent: 'codex' })).toBe('winbox · Codex');
    expect(formatPredictedPlacement({})).toBe('');

    expect(formatWaitBadge({ held: true, wait_reason: 'held', wait_detail: 'Waiting on review' })).toEqual({
      label: 'Held',
      tone: 'amber',
      title: 'Waiting on review',
    });
    expect(formatWaitBadge({ wait_reason: 'wait_for_reset', wait_detail: '5h exhausted' })).toEqual({
      label: 'Waiting for reset',
      tone: 'amber',
      title: '5h exhausted',
    });
    expect(formatWaitBadge({ wait_reason: 'autopilot_paused' })).toEqual({
      label: 'Autopilot paused',
      tone: 'muted',
      title: 'Project autopilot is paused',
    });
    expect(formatWaitBadge({})).toBeNull();
  });

  it('renders Up Next items and wires Bump, Hold/Resume, and inline Steer actions', async () => {
    const q1: QueueItem = {
      issue_id: 'issue-1',
      sid: 'i11111',
      slug: 'windows-installer',
      display_id: 'SYR-11111',
      project_id: 'p1',
      project_name: 'JumpKick',
      kind: 'feature',
      title: 'Windows installer packaging',
      priority: 'P1',
      requeued: true,
      attempt: 1,
      predicted_machine: 'winbox',
      predicted_agent: 'codex',
      predicted_model: 'gpt-5.2',
      steering_note: 'Build and test on Windows',
      hints: { agent: 'codex', model: 'gpt-5.2', os: 'windows', machine: 'winbox' },
    };
    const q2: QueueItem = {
      issue_id: 'issue-2',
      sid: 'i22222',
      slug: 'cache-timeout',
      display_id: 'SYR-22222',
      project_id: 'p1',
      project_name: 'JumpKick',
      kind: 'bug',
      title: 'Fix cache timeout',
      priority: 'P2',
      held: true,
      hold_id: 'hold-2',
      hold_sid: 'h22222',
      wait_reason: 'held',
      wait_detail: 'The user held issue i22222',
      predicted_machine: 'daybreak',
      predicted_agent: 'claude',
      predicted_model: 'opus',
    };

    const apiMock = {
      getQueue: vi.fn().mockResolvedValue({ items: [q1, q2] }),
      reorderQueue: vi.fn().mockResolvedValue({ ok: true, items: [{ ...q2, queue_rank: 1 }, q1] }),
      createHold: vi.fn().mockResolvedValue({ id: 'hold-1' }),
      releaseHold: vi.fn().mockResolvedValue({ id: 'hold-2' }),
      steerIssue: vi.fn().mockResolvedValue({ id: 'issue-1' }),
    };

    TestBed.configureTestingModule({
      imports: [QueueRailComponent],
      providers: [
        { provide: ApiClientService, useValue: apiMock },
        { provide: ViewUiStore, useValue: { firstRun: signal(false), newSession: vi.fn() } },
        {
          provide: WorkStore,
          useValue: {
            projectGroups: signal([]),
            byId: signal({}),
            items: signal([]),
            taskActivity: () => undefined,
          },
        },
        {
          provide: FleetStore,
          useValue: {
            workers: signal([worker('w1', 'daybreak'), worker('w2', 'winbox', { os: 'windows' })]),
            workersById: signal({}),
            loadByWorker: signal({}),
            tasks: signal([]),
          },
        },
        { provide: DecisionsStore, useValue: { entryFor: () => undefined, open: vi.fn() } },
        { provide: IssueStore, useValue: { issues: signal([]) } },
        { provide: ControlStore, useValue: { holds: signal([]) } },
      ],
    });

    const fixture = TestBed.createComponent(QueueRailComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(apiMock.getQueue).toHaveBeenCalled();
    expect(el.querySelector('[data-testid="queue-up-next-section"]')).not.toBeNull();
    const rows = el.querySelectorAll('[data-testid="up-next-item"]');
    expect(rows.length).toBe(2);
    expect(rows[0].querySelector('[data-testid="up-next-sid"]')?.textContent?.trim()).toBe('SYR-11111-windows-installer');
    expect(rows[0].querySelector('[data-testid="up-next-requeued"]')).not.toBeNull();
    expect(rows[0].querySelector('[data-testid="up-next-placement"]')?.textContent?.trim()).toBe('winbox · Codex · gpt-5.2');
    expect(rows[0].querySelector('[data-testid="up-next-steering-note"]')?.textContent).toContain('Build and test on Windows');
    expect(rows[1].querySelector('[data-testid="up-next-wait"]')?.textContent?.trim()).toBe('Held');

    // Click Bump on second item -> calls reorderQueue({ bump_issue_id: 'issue-2' }).
    (rows[1].querySelector('[data-testid="up-next-bump"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(apiMock.reorderQueue).toHaveBeenCalledWith({ bump_issue_id: 'issue-2' });

    // Click Resume on held item -> calls releaseHold('hold-2').
    const updatedRows = el.querySelectorAll('[data-testid="up-next-item"]');
    (updatedRows[0].querySelector('[data-testid="up-next-resume"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(apiMock.releaseHold).toHaveBeenCalledWith('hold-2');

    // Click Hold on unheld item -> calls createHold({ issue_id: 'issue-1' }).
    const rowsAfterResume = el.querySelectorAll('[data-testid="up-next-item"]');
    const tk1Row = Array.from(rowsAfterResume).find((r) => r.getAttribute('data-issue-sid') === 'i11111')!;
    (tk1Row.querySelector('[data-testid="up-next-hold"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(apiMock.createHold).toHaveBeenCalledWith({ issue_id: 'issue-1' });

    // Open Steer inline form and save steering override.
    (tk1Row.querySelector('[data-testid="up-next-steer"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    const form = el.querySelector('[data-testid="up-next-steer-form"]') as HTMLFormElement;
    expect(form).not.toBeNull();
    const noteInput = form.querySelector('[data-testid="steer-note"]') as HTMLInputElement;
    noteInput.value = 'Use Fable 5.2';
    noteInput.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    form.dispatchEvent(new Event('submit'));
    await fixture.whenStable();
    expect(apiMock.steerIssue).toHaveBeenCalledWith(
      'issue-1',
      expect.objectContaining({
        agent: 'codex',
        model: 'gpt-5.2',
        os: 'windows',
        machine: 'winbox',
        steering_note: 'Use Fable 5.2',
      }),
    );
  });
});

describe('stall line in the Work view', () => {
  it('shows the same line as the board card for a quiet session, the facts as its title', () => {
    const stall: SessionStall = { task_id: 'a', chat_id: 'c', state: 'quiet', shape: 'mid_turn', subject: '`npm test`', command_state: 'inert', quiet_since: iso(NOW - 12 * 60_000), at: iso(NOW), facts: 'the facts' };
    const story = storyFor([task('a', 'running')], [act('a', 'working', { label: 'Run: npm test' })], [], undefined, NOW, (k) => (k === 'task:a' ? stall : undefined));
    const line = story.flatMap((p) => p.inFlight).find((l) => l.id === 'a')!;
    expect(line.now).toBe('Quiet 12m: `npm test` shows no CPU or output');
    expect(line.nowTitle).toBe('the facts');
    const plain = storyFor([task('a', 'running')], [act('a', 'working', { label: 'Run: npm test' })]).flatMap((p) => p.inFlight).find((l) => l.id === 'a')!;
    expect(plain.now).not.toContain('Quiet');
  });
});

describe('the ownership tree in the Work Queue', () => {
  it('renders every node with the one recursive row: a shell under its sub-agent, servers in one collapsed group, counts on the parent', () => {
    const t = task('w', 'running', { origin: 'external', title: 'Ownership tree' });
    const a = act('w', 'working', {
      nodes: [
        { id: 'sub', kind: 'subagent', title: 'Docs', state: 'working', label: 'Run: go test', started_at: iso(NOW - 120_000) },
        { id: 'pid:9:1', parent_id: 'sub', kind: 'shell', command: 'go test ./...', state: 'running', started_at: '0001-01-01T00:00:00Z' },
        { id: 'pid:3:1', kind: 'server', command: 'npx @playwright/mcp@latest', state: 'running' },
        { id: 'pid:4:1', kind: 'server', command: 'npx chrome-devtools-mcp', state: 'running' },
        { id: 'pid:5:1', kind: 'shell', command: 'npm run dev', state: 'idle' },
      ],
    });
    const line = storyFor([t], [a]).flatMap((p) => p.inFlight).find((l) => l.id === 'w')!;
    expect(line.children?.map((c) => [c.nodeKind, c.title])).toEqual([
      ['subagent', 'Docs'],
      ['shell', 'npm run dev'],
      ['server', '2 servers'],
    ]);
    expect(line.childSummary).toBe('1 agent · 1 shell · 2 servers');
    const sub = line.children![0];
    expect(sub.children?.map((c) => c.nodeId)).toEqual(['pid:9:1']);
    expect(sub.children![0].now).not.toMatch(/\d+d/); // no age from Go's zero time
    expect(line.children![2].collapsedByDefault).toBe(true);
    expect(line.children![2].children).toHaveLength(2);
  });
});

describe('sub-agent child rows in the Work Queue', () => {
  it('renders running sub-agents as indented child rows and keeps the parent active when its turn ended', () => {
    const extTask = task('ext1', 'idle', { origin: 'external', title: 'Syre impl plan' });
    const extAct = act('ext1', 'done', {
      nodes: [
        {
          id: 'ta',
          kind: 'subagent',
          title: 'F4a checks and incidents',
          agent_type: 'general-purpose',
          state: 'working',
          label: 'Formatting checker.go',
          started_at: iso(NOW - 17 * 60_000),
          since: iso(NOW - 60_000),
          background: true,
          has_output: true,
        },
      ],
    });
    const story = storyFor([extTask], [extAct]);
    const parent = story.flatMap((p) => p.inFlight).find((l) => l.id === 'ext1')!;
    expect(parent).toBeDefined();
    expect(parent.state).toBe('waiting');
    expect(parent.settled).toBe(false);
    expect(parent.detail?.subs).toEqual(['working']);
    expect(parent.children?.length).toBe(1);
    expect(parent.children![0]).toMatchObject({
      id: 'ext1',
      nodeId: 'ta',
      title: 'F4a checks and incidents',
      state: 'working',
    });
    expect(parent.children![0].now).toContain('Formatting checker.go');
    expect(parent.children![0].now).toContain('17m');
  });
});
