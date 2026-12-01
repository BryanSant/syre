import { OTHER_WORK_KEY, OTHER_WORK_NAME, ProjectGroup, WorkItem as ActivityItem, WorkerHeat } from '../../core/models/activity.models';
import { Worker } from '../../core/models/syre.models';
import { SessionActivity } from '../../core/models/activity.models';
import { loadLevelOf } from '../../core/state/activity-logic';
import { WorkItem } from '../../core/state/work-logic';
import { SpinnerDetail, SpinnerMachine, SpinnerState, activityPhrase, agentDisplayName, spinnerDetailOf, spinnerMachine, spinnerStateOf, withDetail } from '../../shared/spinner-logic';

/**
 * Command's "Live work" story (signed-off design): per project its name, the executor's
 * headline, a segmented progress bar, "N in flight on M machines · K queued", the in-flight
 * lines, the queue collapsed, and done lines that fade out over a few minutes. Pure; the
 * component wires it to WorkStore / FleetStore.
 */

/** Done lines stay this long, fading out (ms). */
export const DONE_FADE_MS = 5 * 60_000;

export interface StoryLine {
  key: string;
  id: string;
  sid: string;
  kind: 'task' | 'chat';
  title: string;
  now: string;
  /** The full tool line behind a summarised now (hover title). */
  nowTitle?: string;
  /** The narration line was written by the executor. */
  nowByExecutor: boolean;
  state: SpinnerState;
  coarse: boolean;
  tps?: number;
  agent: string;
  /** The worker it runs on; '' when not placed yet or run by the executor. */
  workerId: string;
  /** The project it belongs to (or "Other work"), for the Machine view's muted label. */
  project: string;
  machines: SpinnerMachine[];
  /** Shells and sub-agents (compact badges on the spinner). */
  detail: SpinnerDetail | null;
  /** 1 = fully visible; done lines fade toward 0.35 before they drop out. */
  opacity: number;
  observed: boolean;
  terminal: boolean;
  /** The mode-UI item (to open its tab); absent for items the tab strip can't show. */
  item?: WorkItem;
}

export interface StoryProject {
  key: string;
  name: string;
  headline: string;
  headlineByExecutor: boolean;
  /** Segment counts for the bar: done (recent), running (incl. held), needs you, queued. */
  bar: { done: number; running: number; needsYou: number; queued: number };
  total: number;
  summary: string;
  inFlight: StoryLine[];
  queued: StoryLine[];
  done: StoryLine[];
  /** Done-today counts per worker id ('' = none), so the Machine view's bars agree. */
  doneByWorker: Record<string, number>;
}

/** A machine's state in the Machine view's header. */
export type MachineStatus = 'online' | 'offline' | 'unreported' | 'none';

/** The Machine view's group: the same lines as the project story, keyed by worker. */
export interface StoryMachine {
  key: string;
  name: string;
  status: MachineStatus;
  /** The machine as the heat avatar shows it; null for the unassigned group. */
  machine: SpinnerMachine | null;
  headline: string;
  headlineByExecutor: boolean;
  bar: { done: number; running: number; needsYou: number; queued: number };
  total: number;
  summary: string;
  inFlight: StoryLine[];
  queued: StoryLine[];
  done: StoryLine[];
}

export type StoryGroup = StoryProject | StoryMachine;

export type LiveWorkView = 'project' | 'machine';

export const UNASSIGNED_KEY = 'machine:none';
export const UNASSIGNED_NAME = 'No machine yet';

export interface StoryInputs {
  groups: readonly ProjectGroup[];
  /** Mode-UI items by id (control label, terminals, finished time). */
  items: Record<string, WorkItem>;
  /** Every mode-UI item (for live terminals, which aren't live-work items). */
  allItems: readonly WorkItem[];
  workers: Record<string, Worker>;
  heat: Record<string, WorkerHeat>;
  now: number;
  /** Start of today: the bar's "done" counts what finished today. */
  today: number;
  /** A terminal's activity (task:<id>): working while a command runs, else at its prompt. */
  terminalActivity?: (taskId: string) => SessionActivity | undefined;
}

/** A user terminal's ring and line: you, held, running a command, or idle at the prompt. */
export function terminalState(mi: WorkItem, a: SessionActivity | undefined): { state: SpinnerState; now: string } {
  if (mi.control === 'YOU') return { state: 'you', now: 'you have control' };
  if (mi.stale) return { state: 'idle', now: 'machine not reporting' };
  if (mi.control === 'SUSPENDED' || mi.control === 'HELD') return { state: 'held', now: 'held' };
  if (a?.state === 'working') return { state: 'working', now: a.label ? `running ${a.label}` : 'running a command' };
  return { state: 'idle', now: 'at the prompt' };
}

function machinesFor(workerId: string, inp: StoryInputs): SpinnerMachine[] {
  const w = workerId ? inp.workers[workerId] : undefined;
  if (!w) return [];
  return [spinnerMachine(w.name, w.status === 'online' ? inp.heat[w.id] : null, w.os)];
}

function doneAt(it: ActivityItem, mi: WorkItem | undefined): number {
  return Date.parse(mi?.finishedAt || it.activity.since || it.activity.at || it.createdAt || '') || 0;
}

/** A session that still exists but whose turn (or task step) ended: idle, not done. */
function isIdle(it: ActivityItem): boolean {
  return it.bucket === 'done' && it.alive;
}

function lineFor(it: ActivityItem, project: string, inp: StoryInputs): StoryLine {
  const mi = inp.items[it.id];
  let state = spinnerStateOf(it.activity, mi?.control);
  if (isIdle(it) && (state === 'done' || state === 'error')) state = 'idle';
  let opacity = 1;
  if (it.bucket === 'done' && !isIdle(it)) {
    const age = Math.max(0, inp.now - doneAt(it, mi));
    opacity = Math.max(0.35, 0.75 - (0.4 * age) / DONE_FADE_MS);
  }
  const tps = it.activity.state === 'speaking' ? it.activity.tokens_per_sec : undefined;
  let now = it.now;
  if (state === 'queued' && !it.workerId && it.nowSource !== 'executor') now = it.activity.label || 'Waiting for a machine';
  else if (it.nowSource !== 'executor' && it.nowSource !== 'activity') now = activityPhrase(state, tps, it.activity.summary || it.activity.label, inp.now - doneAt(it, mi)) || now;
  const detail = spinnerDetailOf(it.activity);
  if (it.nowSource !== 'executor') now = withDetail(now, state, detail);
  return {
    key: `${it.kind}:${it.id}`,
    id: it.id,
    sid: it.sid,
    kind: it.kind,
    title: it.title,
    now,
    nowTitle: it.nowTitle,
    nowByExecutor: it.nowSource === 'executor',
    state,
    coarse: !!it.activity.coarse && it.observed,
    tps: it.activity.state === 'speaking' ? it.activity.tokens_per_sec : undefined,
    agent: it.agent || mi?.agent || '',
    workerId: it.workerId || '',
    project,
    machines: machinesFor(it.workerId, inp),
    detail,
    opacity,
    observed: it.observed,
    terminal: false,
    item: mi,
  };
}

function terminalLine(mi: WorkItem, inp: StoryInputs): StoryLine {
  const you = mi.control === 'YOU';
  const t = terminalState(mi, inp.terminalActivity?.(mi.id));
  return {
    key: `task:${mi.id}`,
    id: mi.id,
    sid: mi.sid,
    kind: 'task',
    title: mi.title,
    now: t.now,
    nowByExecutor: false,
    state: t.state,
    coarse: !you,
    agent: 'terminal',
    workerId: mi.workerId || '',
    project: OTHER_WORK_NAME,
    machines: machinesFor(mi.workerId, inp),
    detail: null,
    opacity: 1,
    observed: false,
    terminal: true,
    item: mi,
  };
}

function plural(n: number, one: string, many = `${one}s`): string {
  return `${n} ${n === 1 ? one : many}`;
}

/** The story for every project with something in flight, queued or just done. */
export function buildStory(inp: StoryInputs): StoryProject[] {
  const out: StoryProject[] = [];
  let other: StoryProject | null = null;
  for (const g of inp.groups) {
    const inFlight: StoryLine[] = [];
    const queued: StoryLine[] = [];
    const done: StoryLine[] = [];
    let doneToday = 0;
    const doneByWorker: Record<string, number> = {};
    for (const it of g.items) {
      if (isIdle(it)) {
        // Still open, between turns: listed for as long as the session exists.
        inFlight.push(lineFor(it, g.name, inp));
        continue;
      }
      if (it.bucket === 'done') {
        const at = doneAt(it, inp.items[it.id]);
        // Only work Syre ran counts toward the bar (an idle observed session isn't "done").
        if (at >= inp.today && !it.observed) {
          doneToday++;
          doneByWorker[it.workerId || ''] = (doneByWorker[it.workerId || ''] ?? 0) + 1;
        }
        // Shells still running after the end keep the line until they exit.
        const running = (it.activity.shells ?? 0) > 0 || !!it.activity.subagents?.length;
        if ((inp.now - at < DONE_FADE_MS || running) && !it.observed) done.push(lineFor(it, g.name, inp));
        continue;
      }
      if (it.bucket === 'queued') queued.push(lineFor(it, g.name, inp));
      else inFlight.push(lineFor(it, g.name, inp));
    }
    if (!inFlight.length && !queued.length && !done.length) continue;
    const needsYou = inFlight.filter((l) => l.state === 'asking').length;
    const idle = inFlight.filter((l) => l.state === 'idle').length;
    const p: StoryProject = {
      key: g.key,
      name: g.name,
      headline: g.headline,
      headlineByExecutor: g.headlineSource === 'executor',
      bar: { done: doneToday, running: inFlight.length - needsYou - idle, needsYou, queued: queued.length },
      total: 0,
      summary: '',
      inFlight,
      queued,
      done,
      doneByWorker,
    };
    if (g.key === OTHER_WORK_KEY) other = p;
    else out.push(p);
  }

  // Your terminals live under "Other work" (they aren't work items, but they are live).
  const terms = inp.allItems.filter((i) => i.sessionKind === 'terminal' && i.live).map((i) => terminalLine(i, inp));
  if (terms.length) {
    other ??= {
      key: OTHER_WORK_KEY,
      name: OTHER_WORK_NAME,
      headline: '',
      headlineByExecutor: false,
      bar: { done: 0, running: 0, needsYou: 0, queued: 0 },
      total: 0,
      summary: '',
      inFlight: [],
      queued: [],
      done: [],
      doneByWorker: {},
    };
    other.inFlight.push(...terms);
    other.bar.running += terms.filter((l) => l.state !== 'idle').length;
  }
  if (other) {
    if (!other.headlineByExecutor) other.headline = 'Sessions you started yourself, plus your terminals';
    out.push(other);
  }

  for (const p of out) {
    const b = p.bar;
    p.total = b.done + b.running + b.needsYou + b.queued;
    const active = p.inFlight.filter((l) => l.state !== 'idle');
    const idle = p.inFlight.length - active.length;
    const machines = new Set(active.map((l) => l.machines[0]?.name).filter(Boolean));
    const parts: string[] = [];
    if (active.length) parts.push(`${active.length} in flight${machines.size ? ` on ${plural(machines.size, 'machine')}` : ''}`);
    if (idle) parts.push(`${idle} idle`);
    if (b.queued) parts.push(`${b.queued} queued`);
    if (b.needsYou) parts.push(`${b.needsYou} need${b.needsYou === 1 ? 's' : ''} you`);
    if (b.done) parts.push(`${b.done} done today`);
    p.summary = parts.join(' · ') || 'nothing running';
  }
  return out;
}

function barOf(inFlight: StoryLine[], queued: number, done: number): StoryProject['bar'] {
  const needsYou = inFlight.filter((l) => l.state === 'asking').length;
  const idle = inFlight.filter((l) => l.state === 'idle').length;
  return { done, running: inFlight.length - needsYou - idle, needsYou, queued };
}

/** "3 in flight · 2 queued · 1 needs you · 2 done today" */
function machineSummary(m: StoryMachine): string {
  const active = m.inFlight.filter((l) => l.state !== 'idle').length;
  const idle = m.inFlight.length - active;
  const b = m.bar;
  const parts: string[] = [];
  if (active) parts.push(`${active} in flight`);
  if (idle) parts.push(`${idle} idle`);
  if (b.queued) parts.push(`${b.queued} queued`);
  if (b.needsYou) parts.push(`${b.needsYou} need${b.needsYou === 1 ? 's' : ''} you`);
  if (b.done) parts.push(`${b.done} done today`);
  return parts.join(' · ') || 'nothing running';
}

/**
 * The Machine view: the project story's own lines regrouped by worker, so both views list
 * the same items. Unplaced work (queued, executor-run) goes in a last "No machine yet"
 * group; observed sessions and terminals sit under the machine they run on.
 */
export function buildMachineStory(projects: readonly StoryProject[], inp: Pick<StoryInputs, 'workers' | 'heat'>): StoryMachine[] {
  const by = new Map<string, StoryMachine>();
  const doneBy = new Map<string, number>();
  const group = (workerId: string): StoryMachine => {
    let m = by.get(workerId);
    if (m) return m;
    const w = workerId ? inp.workers[workerId] : undefined;
    const status: MachineStatus = !workerId ? 'none' : !w ? 'unreported' : w.status === 'online' ? 'online' : 'offline';
    m = {
      key: workerId ? `machine:${workerId}` : UNASSIGNED_KEY,
      name: w?.name || (workerId ? 'Unknown machine' : UNASSIGNED_NAME),
      status,
      machine: w ? spinnerMachine(w.name, w.status === 'online' ? inp.heat[w.id] : null, w.os) : null,
      headline: '',
      headlineByExecutor: false,
      bar: { done: 0, running: 0, needsYou: 0, queued: 0 },
      total: 0,
      summary: '',
      inFlight: [],
      queued: [],
      done: [],
    };
    by.set(workerId, m);
    return m;
  };
  for (const p of projects) {
    for (const l of p.inFlight) group(l.workerId).inFlight.push(l);
    for (const l of p.queued) group(l.workerId).queued.push(l);
    for (const l of p.done) group(l.workerId).done.push(l);
    for (const [w, n] of Object.entries(p.doneByWorker)) doneBy.set(w, (doneBy.get(w) ?? 0) + n);
  }
  return [...by.entries()].sort(([ak, a], [bk, b]) => (ak ? 0 : 1) - (bk ? 0 : 1) || a.name.localeCompare(b.name)).map(([k, m]) => {
    m.bar = barOf(m.inFlight, m.queued.length, doneBy.get(k) ?? 0);
    const b = m.bar;
    m.total = b.done + b.running + b.needsYou + b.queued;
    m.summary = machineSummary(m);
    return m;
  });
}

/** "▸ 7 queued · next: Eviction policy" */
export function queuedLabel(p: Pick<StoryGroup, 'queued'>): string {
  const next = p.queued[0];
  return `${p.queued.length} queued${next ? ` · next: ${next.title}` : ''}`;
}

export interface MachineOsTooltip {
  title: string;
  body: string;
}

/** Format free memory from MiB ("12 GiB free", "4.2 GiB free", "512 MiB free"). */
export function formatFreeMem(totalMB: number, usedMB: number): string {
  const freeMB = Math.max(0, totalMB - usedMB);
  const freeGiB = freeMB / 1024;
  if (freeGiB >= 10) return `${Math.round(freeGiB)} GiB free`;
  if (freeGiB >= 1) return `${freeGiB.toFixed(1)} GiB free`;
  return `${Math.round(freeMB)} MiB free`;
}

/**
 * Multi-line tooltip for the OS icon in Live Work:
 *   Daybreak · Antigravity
 *   Load: light · Slots: 1 of 4 used
 *   Mem: 12 GiB free · CPU: 82% free
 *
 * WorkerMetrics.cpu_percent is already normalized 0..100 across all cores, so
 * 0% free means all cores are maxed out.
 */
export function formatMachineOsTooltip(
  worker: Worker | undefined,
  heat: WorkerHeat | undefined,
  agent: string,
  activeSlots: number,
): MachineOsTooltip {
  const agentLabel = agentDisplayName(agent) || 'Agent';
  if (!worker) {
    return { title: agentLabel, body: 'Not placed on a machine yet' };
  }
  const title = `${worker.name} · ${agentLabel}`;
  if (worker.status !== 'online') {
    return { title, body: 'Offline' };
  }
  const loadWord = heat ? loadLevelOf(heat.score) : 'unknown';
  const maxSlots = worker.max_concurrent || 1;
  const lines = [`Load: ${loadWord} · Slots: ${activeSlots} of ${maxSlots} used`];
  const m = worker.metrics;
  if (m) {
    const parts: string[] = [];
    if (m.mem_total_mb > 0) {
      parts.push(`Mem: ${formatFreeMem(m.mem_total_mb, m.mem_used_mb)}`);
    }
    const cpuFree = Math.round(Math.max(0, Math.min(100, 100 - m.cpu_percent)));
    parts.push(`CPU: ${cpuFree}% free`);
    if (parts.length) lines.push(parts.join(' · '));
  }
  return { title, body: lines.join('\n') };
}
