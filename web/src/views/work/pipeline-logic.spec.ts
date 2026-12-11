import { formatResetTime } from '../../core/models/agent-usage';
import { describe, expect, it } from 'vitest';
import { ActivityNode, LoadHistory, NodeKind, NodeState, SessionActivity, SessionStall } from '../../core/models/activity.models';
import { ChatSession, PolicyDirective, Project, Task, Worker } from '../../core/models/syre.models';
import { extractLastParagraph, groupWork } from '../../core/state/activity-logic';
import { WorkItem, buildWorkItems } from '../../core/state/work-logic';
import {
  activityPhrase,
  describeActivity,
  describeDetail,
  describeSpinner,
  describeUsage,
  formatElapsed,
  loadFill,
  machineInitials,
  orbitDots,
  rippleSeconds,
  spinnerDetailOf,
  spinnerStateOf,
  withDetail,
} from '../../shared/spinner-logic';
import {
  DONE_FADE_MS,
  DONE_FADE_OUT_MS,
  DONE_HOLD_MS,
  SCOREBOARD_WINDOW_MS,
  type StoryLine,
  buildStory,
  childSections,
  fleetMachineRows,
  formatMachineSubtitle,
  formatMachineTooltip,
  storyTotals,
  lineSubtitle,
  nextStoryTransitionAt,
  dormantLabel,
  queuedLabel,
  rankFleetMachines,
  shownLineKeys,
  taskCountLabel,
} from './pipeline-logic';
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
  windowsStartText, machineRole, policyBadge, roleBadge } from '../fleet/fleet-logic';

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
    now,
    today: now - 10 * 3600_000,
    stallOf,
  });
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
    expect(describeUsage({ cpuPercent: 384, cpuCores: 16, rssMb: 1536 })).toBe('24% CPU · 1.5 GB');
    expect(describeUsage({ cpuPercent: 240, rssMb: 256 })).toBe('2.4 cores · 256 MB');
    // No memory read: CPU alone; more than the machine has (a sampling burst) reads 100%; nothing without usage.
    expect(describeUsage({ cpuPercent: 0, cpuCores: 16, rssMb: 0 })).toBe('0% CPU');
    expect(describeUsage({ cpuPercent: 2000, cpuCores: 16, rssMb: 20480 })).toBe('100% CPU · 20 GB');
    expect(describeUsage(null)).toBe('');
    expect(describeActivity('thinking', { agent: 'claude', usage: null })).toBe('Claude · thinking');
    expect(describeActivity('working', { agent: 'claude', usage: { cpuPercent: 1280, cpuCores: 16, rssMb: 2048 } })).toBe(
      'Claude · working · 80% CPU · 2.0 GB',
    );
    // A Work Pipeline row has no machine header over it: its tooltip names the machine it runs on.
    expect(describeActivity('working', { agent: 'claude', machine: 'desk', detail: d, usage: { cpuPercent: 1280, cpuCores: 16, rssMb: 2048 } })).toBe(
      'Claude · working · 2 agents · 3 shells (2 busy) · on desk · 80% CPU · 2.0 GB',
    );
    expect(describeActivity('queued', { agent: 'claude', machine: '' })).toBe('Claude · queued');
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



  it('formats a fleet machine row\'s tooltip with normalized free CPU and memory', () => {
    const w: Worker = {
      ...worker('w1', 'Daybreak'),
      metrics: { cpu_percent: 18, mem_used_mb: 20480, mem_total_mb: 32768, loadavg: 1.2 },
    };
    const tip = formatMachineTooltip(w, { score: 0.29, raw: 0.29, level: 'light', cause: 'cpu', updated_at: '' }, 1);
    expect(tip.title).toBe('Daybreak');
    expect(tip.body).toBe('Load: light · Active: 1\nMem: 12 GiB free · CPU: 82% free');

    // All cores maxed out (100% CPU used) -> 0% CPU free.
    const maxed: Worker = { ...w, metrics: { cpu_percent: 100, mem_used_mb: 32256, mem_total_mb: 32768, loadavg: 16 } };
    const maxedTip = formatMachineTooltip(maxed, { score: 0.95, raw: 1, level: 'heavy', cause: 'cpu', updated_at: '' }, 4);
    expect(maxedTip.title).toBe('Daybreak');
    expect(maxedTip.body).toBe('Load: heavy · Active: 4\nMem: 512 MiB free · CPU: 0% free');

    // Offline: nothing of its last heartbeat.
    expect(formatMachineTooltip({ ...w, status: 'offline' }, undefined, 0)).toEqual({
      title: 'Daybreak',
      body: 'Offline',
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
    // Without per-session process attribution yet, rows do not borrow the host's load.
    expect(a.machines).toEqual([{ name: 'desk', load: null, cause: undefined, os: 'linux' }]);
    expect(p.inFlight.find((l) => l.id === 'b')!.machines[0].load).toBeNull();
    expect(p.queued.map((l) => l.id)).toEqual(['q1', 'q2']);
    expect(p.queued[0].machines).toEqual([]);
    expect(queuedLabel(p)).toBe('2 queued · next: Task q1');
    // Done 1 minute ago shows (fading); done an hour ago doesn't.
    expect(p.done.map((l) => l.id)).toEqual(['d']);
    expect(p.done[0].opacity).toBeLessThan(0.75);
    expect(p.done[0].opacity).toBeGreaterThan(0.35);
  });

  it('scopes each session row to its own process load, not the host\'s', () => {
    const hotWorker = worker('w1', 'desk', {
      facts: { cpu_cores: 16, ram_total_mb: 32768 } as Worker['facts'],
      metrics: {
        cpu_percent: 92,
        mem_used_mb: 24576,
        mem_total_mb: 32768,
        loadavg: 14,
        open_chats: ['c-idle'],
        load: {
          at: iso(NOW),
          agent_cpu_percent: 1320,
          other_cpu_percent: 150,
          agent_rss_mb: 20000,
          other_rss_mb: 4000,
          sessions: [
            { task_id: 't-hot', cpu_percent: 1312, rss_mb: 1536, peak_rss_mb: 2048, procs: 8, score: 0.82, cause: 'cpu' },
            { chat_id: 'c-idle', cpu_percent: 0.5, rss_mb: 256, peak_rss_mb: 300, procs: 1, score: 0.008, cause: 'mem' },
            { external_id: 'ext-mem', cpu_percent: 10, rss_mb: 18022, peak_rss_mb: 18022, procs: 2, score: 0.55, cause: 'mem' },
          ],
        },
      },
    });
    const tasks = [
      task('t-hot', 'running'),
      task('t-unlisted', 'running'),
      task('t-obs', 'running', { origin: 'external', project_id: '', external_id: 'ext-mem', workdir: '/tmp/scratch' }),
    ];
    const chats: ChatSession[] = [
      {
        id: 'c-idle',
        sid: 'ccidle',
        backend: 'agent',
        title: 'Idle chat',
        agent: 'codex',
        worker_id: 'w1',
        project_id: 'p1',
        status: 'idle',
        created_at: iso(NOW - 600_000),
        updated_at: iso(NOW - 120_000),
      } as ChatSession,
    ];
    const story = storyFor(
      tasks,
      [
        act('t-hot', 'working', { label: 'Run: cargo build' }),
        act('t-unlisted', 'thinking'),
        act('t-obs', 'working', { label: 'Indexing' }),
        { chat_id: 'c-idle', state: 'done', since: iso(NOW - 120_000), at: iso(NOW - 120_000) },
      ],
      chats,
      [hotWorker],
    );
    const jk = story.find((p) => p.name === 'JumpKick')!;
    const ext = story.find((p) => p.name === 'External Agents')!;

    const hotRow = jk.inFlight.find((l) => l.id === 't-hot')!;
    expect(hotRow.machines).toEqual([{ name: 'desk', load: 0.82, cause: 'cpu', os: 'linux' }]);
    expect(hotRow.usage).toEqual({ cpuPercent: 1312, cpuCores: 16, rssMb: 1536 });

    const idleChat = jk.inFlight.find((l) => l.id === 'c-idle')!;
    expect(idleChat.machines).toEqual([{ name: 'desk', load: 0.008, cause: 'mem', os: 'linux' }]);
    expect(idleChat.usage).toEqual({ cpuPercent: 0.5, cpuCores: 16, rssMb: 256 });

    // Online machine with process attribution, session has no processes -> cool (0), no usage line.
    const unlisted = jk.inFlight.find((l) => l.id === 't-unlisted')!;
    expect(unlisted.machines).toEqual([{ name: 'desk', load: 0, cause: undefined, os: 'linux' }]);
    expect(unlisted.usage).toBeUndefined();

    // Observed session matched by external_id.
    const obsRow = ext.inFlight.find((l) => l.id === 't-obs')!;
    expect(obsRow.machines).toEqual([{ name: 'desk', load: 0.55, cause: 'mem', os: 'linux' }]);
    expect(obsRow.usage).toEqual({ cpuPercent: 10, cpuCores: 16, rssMb: 18022 });
  });

  it('shows no session load for a row on an offline machine, whatever its last metrics said', () => {
    const sessions = [{ task_id: 't-hot', cpu_percent: 1312, rss_mb: 1536, peak_rss_mb: 2048, procs: 8, score: 0.82, cause: 'cpu' as const }];
    const load = { at: iso(NOW), agent_cpu_percent: 1320, other_cpu_percent: 0, agent_rss_mb: 1536, other_rss_mb: 0, sessions };
    const metrics = { cpu_percent: 92, mem_used_mb: 2048, mem_total_mb: 32768, loadavg: 14, load };
    const rowOf = (w: Worker) =>
      storyFor([task('t-hot', 'running')], [act('t-hot', 'working')], [], [w])
        .find((p) => p.name === 'JumpKick')!
        .inFlight.find((l) => l.id === 't-hot')!;

    const gone = rowOf(worker('w1', 'desk', { status: 'offline', metrics }));
    expect(gone.machines).toEqual([{ name: 'desk', load: null, cause: undefined, os: 'linux' }]);
    expect(gone.usage).toBeUndefined();

    // A score of 0 is left off the wire: the row is light, and still says what the session uses.
    const cool = rowOf(worker('w1', 'desk', { metrics: { ...metrics, load: { ...load, sessions: [{ ...sessions[0], score: undefined, cause: undefined }] } } }));
    expect(cool.machines).toEqual([{ name: 'desk', load: 0, cause: undefined, os: 'linux' }]);
    expect(cool.usage).toEqual({ cpuPercent: 1312, cpuCores: undefined, rssMb: 1536 });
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

  it('folds a session idle over a day under its project as dormant, out of the Idle count', () => {
    const at = (ms: number) => ({ since: iso(NOW - ms), at: iso(NOW - ms) });
    const ext = { origin: 'external' as const, project_id: '', workdir: '/tmp/x' };
    const tasks = [
      task('fresh', 'idle', ext),
      task('old', 'idle', ext),
      task('older', 'idle', ext),
      // Idle as long, but a sub-agent of it still runs: it stays in the list.
      task('oldbusy', 'idle', ext),
    ];
    const sub: ActivityNode = { id: 'n1', kind: 'subagent', state: 'working', title: 'Survey' } as ActivityNode;
    const story = storyFor(tasks, [
      act('fresh', 'done', { coarse: true, ...at(23 * 3600_000) }),
      act('old', 'done', { coarse: true, ...at(25 * 3600_000) }),
      act('older', 'done', { coarse: true, ...at(17 * 24 * 3600_000) }),
      act('oldbusy', 'done', { coarse: true, ...at(30 * 3600_000), nodes: [sub] }),
    ]);
    const other = story.find((p) => p.name === 'External Agents')!;
    expect(other.inFlight.map((l) => l.id).sort()).toEqual(['fresh', 'oldbusy']);
    expect(other.dormant.map((l) => l.id)).toEqual(['old', 'older']);
    expect(other.dormant[1].now).toBe('idle · last turn 17d ago');
    expect(other.counts.idle).toBe(1);
    expect(dormantLabel(other)).toBe('2 dormant · idle over a day');
    // Dormant sessions of two machines are one list, the project's, longest idle last.
    const two = storyFor(
      [task('old', 'idle', ext), task('older', 'idle', { ...ext, worker_id: 'w2' }), task('oldest', 'idle', ext)],
      [
        act('old', 'done', { coarse: true, ...at(25 * 3600_000) }),
        act('older', 'done', { coarse: true, ...at(50 * 3600_000) }),
        act('oldest', 'done', { coarse: true, ...at(90 * 3600_000) }),
      ],
    );
    expect(two.find((p) => p.name === 'External Agents')!.dormant.map((l) => l.id)).toEqual(['old', 'older', 'oldest']);
    // Only dormant sessions: the project is still listed.
    const only = storyFor([task('older', 'idle', ext)], [act('older', 'done', { coarse: true, ...at(48 * 3600_000) })]);
    const onlyExt = only.find((p) => p.name === 'External Agents')!;
    expect(onlyExt.inFlight).toEqual([]);
    expect(onlyExt.dormant.map((l) => l.id)).toEqual(['older']);
  });

  it('says where an idle observed session went on, and links to it', () => {
    const lastTurn = { since: iso(NOW - 12 * 60_000), at: iso(NOW - 12 * 60_000) };
    const ext = { origin: 'external' as const, project_id: '', workdir: '/tmp/x' };
    const tasks = [
      task('old', 'idle', { ...ext, continued_in_task_id: 'new' }),
      task('new', 'running', { ...ext, title: 'Session transcript recovery' }),
      task('orphan', 'idle', { ...ext, continued_in_task_id: 'gone' }),
    ];
    const story = storyFor(tasks, [act('old', 'done', lastTurn), act('new', 'working'), act('orphan', 'done', lastTurn)]);
    const lines = story.flatMap((p) => p.inFlight);
    const old = lines.find((l) => l.id === 'old')!;
    expect(old.now).toBe('continued in “Session transcript recovery”');
    expect(old.continuedIn?.id).toBe('new');
    const orphan = lines.find((l) => l.id === 'orphan')!;
    expect(orphan.now).toBe('continued in a background session');
    expect(orphan.continuedIn).toBeUndefined();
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

    // Detached dormant chat is removed from Work Pipeline immediately even if open_chats hasn't refreshed yet.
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

describe('sessions under their project', () => {
  it('lists each project once, its rows straight under it whatever machine each runs on', () => {
    const tasks = [
      task('a', 'running'),
      task('b', 'running', { worker_id: 'w2' }),
      task('c', 'waiting_input'),
      task('u', 'running', { worker_id: '' }),
      task('q1', 'queued', { worker_id: '' }),
      task('d', 'completed', { completed_at: iso(NOW - 60_000) }),
      task('o', 'running', { origin: 'external', project_id: '', workdir: '/tmp/scratch', worker_id: 'w2' }),
      task('sh', 'running', { agent: 'shell', session_kind: 'terminal', project_id: '', prompt: '', worker_id: 'w2' }),
    ];
    const acts = [act('a', 'working'), act('b', 'speaking'), act('u', 'working'), act('o', 'working', { coarse: true, source: 'hook' })];
    const projects = storyFor(tasks, acts);
    expect(projects.map((p) => p.name)).toEqual(['JumpKick', 'External Agents']);
    const [jk, ext] = projects;
    // Rows of two machines and one no machine has yet are one list; a terminal is no row.
    expect(jk.inFlight.map((l) => l.id).sort()).toEqual(['a', 'b', 'c', 'u']);
    expect(jk.inFlight.map((l) => l.workerId).sort()).toEqual(['', 'w1', 'w1', 'w2']);
    expect(jk.done.map((l) => l.id)).toEqual(['d']);
    expect(jk.queued.map((l) => l.id)).toEqual(['q1']);
    expect(ext.inFlight.map((l) => l.id)).toEqual(['o']);
    expect(jk).not.toHaveProperty('machines');
    // The same input gives the same order, and it does not follow the machines' names.
    const order = jk.inFlight.map((l) => l.id);
    expect(storyFor(tasks, acts)[0].inFlight.map((l) => l.id)).toEqual(order);
    const renamed = storyFor(tasks, acts, [], [worker('w1', 'zeta'), worker('w2', 'alpha')]);
    expect(renamed[0].inFlight.map((l) => l.id)).toEqual(order);
  });

  it('keeps a row whose machine is offline or no longer reported, saying so in its spinner', () => {
    const [off] = storyFor([task('b', 'running', { worker_id: 'w2' })], [], [], [worker('w1', 'desk'), worker('w2', 'mini-pc', { status: 'offline' })]);
    expect(off.inFlight.map((l) => l.id)).toEqual(['b']);
    expect(off.inFlight[0].machines).toEqual([{ name: 'mini-pc', load: null, cause: undefined, os: 'linux' }]);
    const [gone] = storyFor([task('a', 'running')], [act('a', 'working')], [], []);
    expect(gone.inFlight.map((l) => l.id)).toEqual(['a']);
    expect(gone.inFlight[0].machines).toEqual([]);
  });

  it('counts every project together for the one status strip', () => {
    const tasks = [
      task('a', 'running'),
      task('c', 'waiting_input'),
      task('q1', 'queued', { worker_id: '' }),
      task('o', 'running', { origin: 'external', project_id: '', workdir: '/tmp/scratch' }),
    ];
    const projects = storyFor(tasks, [act('a', 'working'), act('o', 'working', { coarse: true, source: 'hook' })]);
    expect(projects.length).toBe(2);
    const t = storyTotals(projects);
    expect(t.counts).toEqual({ needsYou: 1, active: 2, queued: 1, idle: 0, done: 0 });
    expect(t.scoreboard.active.map((i) => i.id).sort()).toEqual(['a', 'o']);
  });
});

describe('fleet machine rows', () => {
  it('lists each machine with its sessions, active count, next queued and badge', () => {
    const workers = [
      worker('w1', 'desk', { admission: { state: 'accepting' }, metrics: { cpu_percent: 45.2, mem_used_mb: 7000, mem_total_mb: 10000, loadavg: 3.24 } }),
      worker('w2', 'mac', { status: 'offline' }),
    ];
    const tasks = [task('a', 'running'), task('q', 'queued')];
    const groups = groupWork({ projects: [project], repos: [], tasks, chats: [], activityOf: () => undefined });
    const items = buildWorkItems({ tasks, chats: [], workers: { w1: workers[0], w2: workers[1] }, projects: [project], repos: [], questions: [], holds: [], interactive: () => false, reviewed: {}, now: NOW });
    const rows = machineRows({ workers, tasks, groups, items: Object.fromEntries(items.map((i) => [i.id, i])), allItems: items, load: {}, now: NOW, directives: [] });
    expect(rows[0]).toMatchObject({ badge: 'OK', running: 1, next: 'Task q', usage: 'cpu 45% · mem 70% · load avg 3.2' });
    expect(rows[0].sessions.map((s) => [s.title, s.project, s.state])).toEqual([['Task a', 'JumpKick', 'thinking']]);
    expect(rows[1]).toMatchObject({ badge: 'OFFLINE', usage: '', loadText: 'no load data while offline' });
    // FULL comes from the hub's admission state.
    expect(machineBadge(worker('x', 'x'), 1)).toBe('OK');
    expect(machineBadge(worker('x', 'x'), 0)).toBe('IDLE');
    expect(machineBadge(worker('x', 'x', { admission: { state: 'full' } }), 4)).toBe('FULL');
    expect(machineBadge(worker('x', 'x', { admission: { state: 'holding' } }), 1)).toBe('FULL');
    expect(machineBadge(worker('x', 'x', { drained: true }), 0)).toBe('DRAINING');
    expect(machineBadge(worker('x', 'x', { status: 'offline', reconnecting_after_sleep: true }), 0)).toBe('RECONNECTING');

    // An agent started outside Syre counts while it works, like Syre's own; idle, it doesn't.
    const extWorker = worker('w-ext', 'daybreak');
    const extTasks = [task('ext-run', 'running', { origin: 'external', worker_id: 'w-ext' }), task('ext-idle', 'idle', { origin: 'external', worker_id: 'w-ext' })];
    const extRows = machineRows({ workers: [extWorker], tasks: extTasks, groups: [], items: {}, allItems: [], load: {}, now: NOW, directives: [] });
    expect(extRows[0]).toMatchObject({ badge: 'OK', running: 1 });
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
    const pause: PolicyDirective = { id: '1', sid: 'drpause', kind: 'machine.pause', target: 'w1', params: {}, provenance: '', until: until.toISOString(), created_at: iso(NOW) };
    const throttle: PolicyDirective = { id: '2', sid: 'drthr', kind: 'machine.throttle', target: 'w1', params: { max_concurrency: 1 }, created_at: iso(NOW), provenance: '' };
    const past: PolicyDirective = { id: '3', sid: 'drold', kind: 'machine.drain', target: 'w1', params: {}, provenance: '', until: iso(NOW - 1000), created_at: iso(NOW) };
    const ended: PolicyDirective = { id: '4', sid: 'drend', kind: 'machine.pause', target: 'w1', params: {}, provenance: '', ended_at: iso(NOW), created_at: iso(NOW) };
    const other: PolicyDirective = { id: '5', sid: 'drelse', kind: 'machine.drain', target: 'w9', params: {}, provenance: '', created_at: iso(NOW) };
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
      params: { fallback: 'claude', scope: 'agent' }, provenance: '', created_at: iso(NOW),
    };
    const acct: PolicyDirective = {
      id: 'a', sid: 'dra', kind: 'provider.disable', target: 'claude2', until: until.toISOString(),
      params: { scope: 'account', fallback: 'grok' }, provenance: '', created_at: iso(NOW),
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
    expect(spoolNote(worker('x', 'x', { spool: { ...spool, records: 7, oldest_unsent_at: iso(NOW - 600_000) } }), NOW)).toBe('7 records waiting to be sent (oldest 10m) · 3.0 MB');
    expect(spoolNote(worker('x', 'x', { spool: { ...spool, full: true, full_reason: 'over 256 MB' } }), NOW)).toContain('spool full (over 256 MB)');
    expect(spoolSummary(worker('x', 'x', { spool: { ...spool, records: 2, oldest_unsent_at: iso(NOW - 5000) } }), NOW)).toBe(
      '3.0 MB of 256 MB · 2 records not yet acknowledged · oldest unsent 5s ago',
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
      tier: 'raw',
      retention: '7 days',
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
      retention: '90 days',
      workers: [{ worker_id: 'w1', samples: Array.from({ length: 24 }, () => null) }],
    };
    expect(loadStrip(h, 'w1').length).toBe(24);
    expect(loadStrip(h, 'not-in-history').length).toBe(24);
  });

  it('explains why queued work waits', () => {
    const workers = [worker('w1', 'mac', { admission: { state: 'full', reason: 'at configured throttle limit' } }), worker('w2', 'desk', { drained: true }), worker('w3', 'wsl', { agents: ['codex'] })];
    const tasks = [task('r', 'running'), task('q', 'queued', { worker_id: '' }), task('p', 'queued', { worker_id: 'w1' })];
    const q = queueReasons(tasks, workers, (t) => t.title ?? '');
    expect(q.map((e) => e.sid)).toEqual(['tq', 'tp']);
    expect(q[0].reasons.map((r) => r.text)).toEqual(['mac: at configured throttle limit', 'desk draining', 'wsl ✗ no claude']);
    expect(q[1].reasons.map((r) => r.text)).toEqual(['mac: at configured throttle limit']);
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

describe('nested child sessions (SYR-J8JNK)', () => {
  it('nests child tasks under their parent, and never shows one whose parent is unknown at the top', () => {
    vi.spyOn(console, 'error').mockImplementation(() => undefined);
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
  });

  it('nests a cross-project child under its parent, in the parent\'s project', () => {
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
    const rows = projStory.flatMap((p) => p.inFlight);
    expect(rows.map((l) => l.id)).toEqual(['p-proj']);
    expect(rows[0].children?.map((c) => c.id)).toEqual(['c-other']);
  });
});

describe('queue scoreboard (24h sliding window)', () => {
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

    const totals = storyTotals(story);
    expect(totals.counts).toEqual({ needsYou: 0, active: 0, queued: 0, idle: 1, done: 2 });
    expect(totals.scoreboard.done.map((i) => i.id)).toEqual(['c-closed-recent', 't-done-20h']);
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

describe('the ownership tree in the Work Pipeline', () => {
  it('lists every node under its parent in the order syred sent, with recursive counts and the elapsed time apart from the line', () => {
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
      ['server', 'npx @playwright/mcp@latest'],
      ['server', 'npx chrome-devtools-mcp'],
      ['shell', 'npm run dev'],
    ]);
    expect(line.childSummary).toBe('1 agent · 2 shells · 2 servers');
    const sub = line.children![0];
    expect(sub.children?.map((c) => c.nodeId)).toEqual(['pid:9:1']);
    expect(sub.elapsed).toBe('2m');
    expect(sub.detail?.shells).toBe(1);
    expect(sub.detail?.shellsBusy).toBe(1);
    expect(sub.children![0].elapsed).toBeUndefined(); // no age from Go's zero time
  });

  it("shows 2 lines for summarized shells, 1 line for servers (keeping the command in the tooltip)", () => {
    const t = task('w', 'running', { origin: 'external', title: 'Shell display' });
    const a = act('w', 'working', {
      nodes: [
        // The hub folds the agent's description into summary: the title alone is not the line.
        { id: 'sh-titled', kind: 'shell', title: 'Run E2E suite', command: 'npx playwright test', summary: 'Run E2E suite', state: 'running' },
        { id: 'sh-summary', kind: 'shell', command: 'go test ./...', summary: 'running tests', state: 'running' },
        { id: 'sh-bare', kind: 'shell', command: './scripts/release.sh v1', state: 'running' },
        { id: 'sh-idle', kind: 'shell', command: 'bash', state: 'idle' },
        { id: 'sh-left', kind: 'shell', command: 'npm run dev', state: 'running', dangling: true },
        { id: 'srv', kind: 'server', command: 'npx @playwright/mcp@latest', state: 'running' },
        { id: 'srv-desc', kind: 'server', title: 'Browser MCP', command: 'npx chrome-devtools-mcp', summary: 'Browser MCP', state: 'running' },
        { id: 'srv-left', kind: 'server', command: 'npx @playwright/mcp@latest', summary: 'Playwright', state: 'running', dangling: true },
      ],
    });
    const kids = storyFor([t], [a]).flatMap((p) => p.inFlight).find((l) => l.id === 'w')!.children!;
    expect(kids.map((c) => [c.nodeId, c.title, !!c.titleMono, c.now, !!c.nowMono])).toEqual([
      ['sh-titled', 'Run E2E suite', false, 'npx playwright test', true],
      ['sh-summary', 'running tests', false, 'go test ./...', true],
      ['sh-bare', './scripts/release.sh v1', true, '', false],
      ['sh-idle', 'bash', true, 'idle', false],
      ['sh-left', 'npm run dev', true, 'left running', false],
      ['srv', 'npx @playwright/mcp@latest', true, '', false],
      ['srv-desc', 'Browser MCP', false, '', false],
      ['srv-left', 'Playwright', false, 'left running', false],
    ]);
    expect(kids.find((c) => c.nodeId === 'srv-desc')?.nowTitle).toBe('npx chrome-devtools-mcp');
  });

  it('groups the children of a row under Sub-agents, Tasks, Shells and Servers, each in order', () => {
    const l = (key: string, nodeKind?: NodeKind) => ({ key, nodeKind }) as StoryLine;
    const kids = [l('s1', 'server'), l('a1', 'subagent'), l('sh1', 'shell'), l('t1'), l('a2', 'agent'), l('s2', 'server')];
    expect(childSections(kids).map((s) => [s.id, s.label, s.lines.map((x) => x.key)])).toEqual([
      ['agents', 'Sub-agents', ['a1', 'a2']],
      ['tasks', 'Tasks', ['t1']],
      ['shells', 'Shells', ['sh1']],
      ['servers', 'Servers', ['s1', 's2']],
    ]);
    expect(childSections([l('sh1', 'shell')]).map((s) => s.id)).toEqual(['shells']);
  });

  it('a collapsed row says what hangs under it, unless the orchestrator or a stall has the line', () => {
    const base = { now: 'Run: go test', childSummary: '1 agent · 2 shells', children: [{} as StoryLine] } as StoryLine;
    expect(lineSubtitle(base, true)).toBe('1 agent · 2 shells');
    expect(lineSubtitle(base, false)).toBe('Run: go test');
    expect(lineSubtitle({ ...base, nowByOrchestrator: true }, true)).toBe('Run: go test');
    expect(lineSubtitle({ ...base, stalled: true }, true)).toBe('Run: go test');
    expect(lineSubtitle({ ...base, children: undefined }, true)).toBe('Run: go test');
  });

  it('the rows on show are the lines and, under an open row, its children by section', () => {
    const l = (key: string, nodeKind?: NodeKind, children?: StoryLine[]) => ({ key, nodeKind, children }) as StoryLine;
    const sub = l('sub', 'subagent', [l('sub-sh', 'shell')]);
    const row = l('row', undefined, [l('srv', 'server'), sub, l('sh', 'shell')]);
    const open = new Set<string>();
    const collapsed = (x: StoryLine) => !open.has(x.key);
    expect(shownLineKeys([row, l('next')], collapsed)).toEqual(['row', 'next']);
    open.add('row');
    expect(shownLineKeys([row, l('next')], collapsed)).toEqual(['row', 'sub', 'sh', 'srv', 'next']);
    open.add('sub');
    expect(shownLineKeys([row], collapsed)).toEqual(['row', 'sub', 'sub-sh', 'sh', 'srv']);
  });

  it('shows every running node exactly once, under its parent, never at the top with a parent (random trees)', () => {
    let seed = 0x5eed;
    const rand = (n: number) => {
      seed = (seed * 1103515245 + 12345) & 0x7fffffff;
      return seed % n;
    };
    const kinds: NodeKind[] = ['subagent', 'agent', 'shell', 'server'];
    const states: NodeState[] = ['running', 'working', 'thinking', 'idle', 'done', 'failed'];
    for (let round = 0; round < 300; round++) {
      const nodes: ActivityNode[] = [];
      const count = rand(14);
      for (let i = 0; i < count; i++) {
        const parent = i > 0 && rand(3) > 0 ? nodes[rand(i)] : undefined;
        nodes.push({
          id: `n${i}`,
          parent_id: parent?.id,
          kind: kinds[rand(kinds.length)],
          state: states[rand(states.length)],
          title: `node ${i}`,
          command: `cmd ${i}`,
        });
      }
      const t = task('w', 'running', { origin: 'external', title: 'Random tree' });
      const line = storyFor([t], [act('w', 'working', { nodes })]).flatMap((p) => p.inFlight).find((x) => x.id === 'w')!;
      const finished = (n: ActivityNode) => n.state === 'done' || n.state === 'failed';
      const byId = new Map(nodes.map((n) => [n.id, n]));
      // A node shows when it and every node above it still run (a finished node's are in the dock).
      const shows = (n: ActivityNode): boolean => !finished(n) && (!n.parent_id || shows(byId.get(n.parent_id)!));
      const seen = new Map<string, string>();
      const walk = (list: readonly StoryLine[], parent: string) => {
        for (const sec of childSections(list)) {
          for (const c of sec.lines) {
            expect(seen.has(c.nodeId!), `node ${c.nodeId} shown twice`).toBe(false);
            seen.set(c.nodeId!, parent);
            walk(c.children ?? [], c.nodeId!);
          }
        }
      };
      walk(line.children ?? [], '');
      const want = nodes.filter(shows);
      expect([...seen.keys()].sort()).toEqual(want.map((n) => n.id).sort());
      for (const n of want) expect(seen.get(n.id)).toBe(n.parent_id ?? '');
    }
  });
});

describe('sub-agent child rows in the Work Pipeline', () => {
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
      elapsed: '17m',
    });
    expect(parent.children![0].now).toBe('Formatting checker.go');
  });
});

describe('formatMachineSubtitle', () => {
  it('formats online machines with load level, percentage, and free memory', () => {
    const w = worker('w1', 'daybreak', {
      metrics: { cpu_percent: 20, mem_used_mb: 4096, mem_total_mb: 16384, loadavg: 1.2 },
    });
    expect(formatMachineSubtitle(w, { score: 0.18 })).toEqual({
      text: 'light 18% · 12 GiB free',
      color: 'var(--sy-load-light)',
    });
    expect(
      formatMachineSubtitle(
        worker('w1', 'daybreak', {
          metrics: { cpu_percent: 55, mem_used_mb: 12083, mem_total_mb: 16384, loadavg: 4.1 },
        }),
        { score: 0.58 },
      ),
    ).toEqual({
      text: 'medium 58% · 4.2 GiB free',
      color: 'var(--sy-load-medium)',
    });
    expect(
      formatMachineSubtitle(
        worker('w1', 'daybreak', {
          metrics: { cpu_percent: 90, mem_used_mb: 15872, mem_total_mb: 16384, loadavg: 8.5 },
        }),
        { score: 0.88 },
      ),
    ).toEqual({
      text: 'heavy 88% · 512 MiB free',
      color: 'var(--sy-load-heavy)',
    });
  });

  it('falls back to CPU free when total memory is 0, and handles missing load/metrics', () => {
    const cpuOnly = worker('w1', 'box', {
      metrics: { cpu_percent: 24, mem_used_mb: 0, mem_total_mb: 0, loadavg: 0.5 },
    });
    expect(formatMachineSubtitle(cpuOnly, { score: 0.25 })).toEqual({
      text: 'light 25% · 76% CPU free',
      color: 'var(--sy-load-light)',
    });
    expect(formatMachineSubtitle(worker('w1', 'box'), undefined)).toEqual({
      text: 'online',
      color: 'var(--sy-text-muted)',
    });
    expect(
      formatMachineSubtitle(
        worker('w1', 'box', {
          metrics: { cpu_percent: 10, mem_used_mb: 4096, mem_total_mb: 16384, loadavg: 0.2 },
        }),
        undefined,
      ),
    ).toEqual({
      text: 'online · 12 GiB free',
      color: 'var(--sy-text-muted)',
    });
  });

  it('prefixes drained, admission holds, and policy refusals', () => {
    const drained = worker('w1', 'box', {
      drained: true,
      metrics: { cpu_percent: 10, mem_used_mb: 4096, mem_total_mb: 16384, loadavg: 0.3 },
    });
    expect(formatMachineSubtitle(drained, { score: 0.18 })).toEqual({
      text: 'drained · light 18% · 12 GiB free',
      color: 'var(--sy-load-light)',
    });

    const throttled = worker('w1', 'box', { admission: { state: 'full' } });
    expect(formatMachineSubtitle(throttled, undefined)).toEqual({
      text: 'throttled',
      color: 'var(--sy-amber)',
    });

    const quiet = worker('w1', 'box', {
      policy_refusing: { rule: 'quiet_hours', message: 'Quiet hours' },
    });
    expect(formatMachineSubtitle(quiet, { score: 0.12 })).toEqual({
      text: 'quiet hours · light 12%',
      color: 'var(--sy-load-light)',
    });
  });

  it('is amber without a load score only for a hold the hub or the policy set, and names a policy rule as Fleet does', () => {
    expect(formatMachineSubtitle(worker('w1', 'box', { drained: true }), undefined)).toEqual({
      text: 'drained',
      color: 'var(--sy-text-muted)',
    });
    expect(formatMachineSubtitle(worker('w1', 'box', { admission: { state: 'paused' } }), undefined)).toEqual({
      text: 'paused',
      color: 'var(--sy-text-muted)',
    });
    for (const [rule, word] of [
      ['role', 'control only'],
      ['min_free_ram', 'RAM floor'],
      ['max_sessions', 'at max sessions'],
      ['reserve_cpu', 'busy'],
      ['user_active', 'policy'],
    ]) {
      const w = worker('w1', 'box', { policy_refusing: { rule, message: 'held' } });
      expect(formatMachineSubtitle(w, undefined)).toEqual({ text: word, color: 'var(--sy-amber)' });
      expect(policyBadge(rule)).toBe(word.toUpperCase());
    }
    // A drained machine's admission state and policy refusal are not named as well.
    const both = worker('w1', 'box', { drained: true, admission: { state: 'full' }, policy_refusing: { rule: 'role', message: 'held' } });
    expect(formatMachineSubtitle(both, undefined).text).toBe('drained');
  });

  it('formats offline, starting and reconnecting machines without the load of their last heartbeat', () => {
    const heavy = { score: 0.9 };
    expect(formatMachineSubtitle(worker('w1', 'box', { status: 'offline' }), heavy)).toEqual({
      text: 'offline',
      color: 'var(--sy-text-muted)',
    });
    expect(formatMachineSubtitle(worker('w1', 'box', { status: 'offline', launch_state: 'starting' }), heavy)).toEqual({
      text: 'starting',
      color: 'var(--sy-text-muted)',
    });
    expect(formatMachineSubtitle(worker('w1', 'box', { status: 'offline', reconnecting_after_sleep: true }), heavy)).toEqual({
      text: 'reconnecting',
      color: 'var(--sy-text-muted)',
    });
  });
});

describe('the Fleet section of the Work Pipeline', () => {
  const names = (ws: Worker[]) => ws.map((w) => w.name);

  it('ranks online machines first, then the most loaded, then by name and id', () => {
    const workers = [
      worker('w1', 'alpha'),
      worker('w2', 'bravo'),
      worker('w3', 'charlie', { status: 'offline' }),
      worker('w4', 'delta'),
      worker('w5', 'echo'),
      worker('w6', 'echo'),
      worker('w0', 'aardvark', { status: 'offline' }),
    ];
    const load = {
      w1: { score: 0.2 },
      w2: { score: 0.8 },
      // Offline: the score of its last heartbeat does not rank it.
      w3: { score: 0.99 },
      w5: { score: 0.5 },
      w6: { score: 0.5 },
    };
    // delta is online with no score: after every online machine with one, before the offline ones.
    expect(rankFleetMachines(workers, load).map((w) => w.id)).toEqual(['w2', 'w5', 'w6', 'w1', 'w4', 'w0', 'w3']);
    // The order it is given the machines in changes nothing.
    expect(rankFleetMachines([...workers].reverse(), load).map((w) => w.id)).toEqual(['w2', 'w5', 'w6', 'w1', 'w4', 'w0', 'w3']);
    // A score of 0 is a score.
    expect(names(rankFleetMachines([worker('w1', 'alpha'), worker('w2', 'bravo')], { w2: { score: 0 } }))).toEqual(['bravo', 'alpha']);
  });

  it('compares load in whole percent, so jitter under a percent swaps no rows', () => {
    const workers = [worker('w1', 'alpha'), worker('w2', 'bravo')];
    expect(names(rankFleetMachines(workers, { w1: { score: 0.412 }, w2: { score: 0.414 } }))).toEqual(['alpha', 'bravo']);
    expect(names(rankFleetMachines(workers, { w1: { score: 0.406 }, w2: { score: 0.414 } }))).toEqual(['alpha', 'bravo']);
    // A whole percent more does.
    expect(names(rankFleetMachines(workers, { w1: { score: 0.41 }, w2: { score: 0.42 } }))).toEqual(['bravo', 'alpha']);
  });

  it('shows the first four and counts the rest, and a machine that becomes the most loaded comes first', () => {
    const workers = ['a', 'b', 'c', 'd', 'e', 'f'].map((n, i) => worker(`w${i}`, n));
    const load: Record<string, { score: number }> = {
      w0: { score: 0.6 },
      w1: { score: 0.5 },
      w2: { score: 0.4 },
      w3: { score: 0.3 },
      w4: { score: 0.2 },
      w5: { score: 0.1 },
    };
    const before = fleetMachineRows(workers, load);
    expect(names(before.shown)).toEqual(['a', 'b', 'c', 'd']);
    expect(before.more).toBe(2);
    // f was not among the four shown.
    const after = fleetMachineRows(workers, { ...load, w5: { score: 0.95 } });
    expect(names(after.shown)).toEqual(['f', 'a', 'b', 'c']);
    expect(after.more).toBe(2);

    const few = fleetMachineRows(workers.slice(0, 4), load);
    expect(few.shown).toHaveLength(4);
    expect(few.more).toBe(0);
    expect(fleetMachineRows([], {})).toEqual({ shown: [], more: 0 });
  });

  it('words a task count in lower case, zero included', () => {
    expect(taskCountLabel(0)).toBe('0 tasks');
    expect(taskCountLabel(1)).toBe('1 task');
    expect(taskCountLabel(12)).toBe('12 tasks');
  });
});
