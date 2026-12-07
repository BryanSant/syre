import { OTHER_WORK_KEY, ProjectGroup, WorkItem as ActivityItem, WorkerLoad, activeSubagentJobs, subagentStateOfJob } from '../../core/models/activity.models';
import { QueueItem, Worker } from '../../core/models/syre.models';
import { ACTIVITY_READY_LABEL, SessionActivity, SessionStall } from '../../core/models/activity.models';
import { loadLevelOf, newSessionLabel } from '../../core/state/activity-logic';
import { WorkItem, sessionStallLine } from '../../core/state/work-logic';
import { SPINNER_WORDS, SpinnerDetail, SpinnerMachine, SpinnerState, activityPhrase, agentDisplayName, formatElapsed, spinnerDetailOf, spinnerMachine, spinnerStateOf, withDetail } from '../../shared/spinner-logic';

/**
 * Work's "Queue" story (signed-off design): per project its name, the orchestrator's
 * headline, a segmented progress bar, "N in flight on M machines · K queued", the in-flight
 * lines, the queue collapsed, and done lines that fade out over a few minutes. Pure; the
 * component wires it to WorkStore / FleetStore.
 */

/** Done checkmark and settlement text hold this long before fading into the idle look (ms). */
export const DONE_HOLD_MS = 60_000;

/** Duration of the done checkmark + settlement text fade-out before swapping to idle (ms). */
export const DONE_FADE_OUT_MS = 600;

/** Terminated (non-alive) done lines stay this long before dropping out (ms). */
export const DONE_FADE_MS = 5 * 60_000;

/** Sliding window for Queue scoreboard counts and the Scoreboard dialog (ms). */
export const SCOREBOARD_WINDOW_MS = 24 * 60 * 60_000;

export type ScoreboardCategory = 'needsYou' | 'active' | 'queued' | 'idle' | 'done';

export const SCOREBOARD_CATEGORIES: ReadonlyArray<{ id: ScoreboardCategory; label: string }> = [
  { id: 'needsYou', label: 'Needs you' },
  { id: 'active', label: 'Active' },
  { id: 'queued', label: 'Queued' },
  { id: 'idle', label: 'Idle' },
  { id: 'done', label: 'Done' },
];

export interface ScoreboardCounts {
  needsYou: number;
  active: number;
  queued: number;
  idle: number;
  done: number;
}

export interface ScoreboardItem {
  key: string;
  id: string;
  sid: string;
  kind: 'task' | 'chat';
  category: ScoreboardCategory;
  title: string;
  /** True when the session has no real title yet (renders as italic "New session"). */
  untitled?: boolean;
  detail: string;
  state: SpinnerState;
  agent: string;
  workerId: string;
  machine: string;
  os?: string;
  project: string;
  /** Epoch ms used for relative age ("15 min ago", "13 hours ago"). */
  atMs: number;
  item?: WorkItem;
}

export type ScoreboardBuckets = Record<ScoreboardCategory, ScoreboardItem[]>;

export function emptyScoreboard(): ScoreboardBuckets {
  return { needsYou: [], active: [], queued: [], idle: [], done: [] };
}

export function countsFromScoreboard(s: ScoreboardBuckets): ScoreboardCounts {
  return {
    needsYou: s.needsYou.length,
    active: s.active.length,
    queued: s.queued.length,
    idle: s.idle.length,
    done: s.done.length,
  };
}

/** Formats an epoch timestamp as relative age ("just now", "15 min ago", "13 hours ago"). */
export function formatRelativeAge(atMs: number, now: number): string {
  if (!Number.isFinite(atMs) || atMs <= 0) return 'just now';
  const diffMs = Math.max(0, now - atMs);
  const mins = Math.floor(diffMs / 60_000);
  if (mins < 1) return 'just now';
  if (mins < 60) return `${mins} min ago`;
  const hours = Math.floor(mins / 60);
  if (hours === 1) return '1 hour ago';
  if (hours < 24) return `${hours} hours ago`;
  const days = Math.floor(hours / 24);
  return days === 1 ? '1 day ago' : `${days} days ago`;
}

export interface StoryLine {
  key: string;
  id: string;
  sid: string;
  kind: 'task' | 'chat';
  title: string;
  /** True when the session has no real title yet (renders as italic "New session"). */
  untitled?: boolean;
  /** Creation timestamp (ISO), used to number multiple untitled "New session" rows deterministically. */
  createdAt?: string;
  now: string;
  /** The full tool line (working) or last settlement paragraph (done) for hover tooltip. */
  nowTitle?: string;
  /** Optional bold header for the now hover tooltip (e.g. "Done" on settlement tooltips). */
  nowTooltipTitle?: string;
  /** Wrap the now tooltip as prose instead of single-line ellipsis truncation. */
  nowWrap?: boolean;
  /** The narration line was written by the orchestrator. */
  nowByOrchestrator: boolean;
  state: SpinnerState;
  /** True during the brief fade-out at the end of DONE_HOLD_MS before replacing with idle. */
  doneFading: boolean;
  /** True for alive sessions between turns (whether holding done or already idle); excluded from in-flight counts. */
  settled: boolean;
  /** Next epoch ms when this line's done hold or fade phase changes, for exact timer scheduling. */
  doneUntil?: number;
  coarse: boolean;
  tps?: number;
  agent: string;
  /** The worker it runs on; '' when not placed yet or run by the orchestrator. */
  workerId: string;
  /** The project it belongs to (or "External Agents"), for the Machine view's muted label. */
  project: string;
  machines: SpinnerMachine[];
  /** Shells and sub-agents (compact badges on the spinner). */
  detail: SpinnerDetail | null;
  /** 1 = fully visible; terminated done lines fade toward 0.35 after DONE_HOLD_MS before they drop out. */
  opacity: number;
  observed: boolean;
  terminal: boolean;
  /** Owning parent task ID when this session was spawned inside another session's process tree. */
  parentTaskId?: string;
  /** When set, this child line represents a running sub-agent job inside its parent session. */
  subagentJobId?: string;
  /** Real child sessions and running sub-agents spawned by this session (rendered indented/collapsible). */
  children?: StoryLine[];
  /** The mode-UI item (to open its tab); absent for items the tab strip can't show. */
  item?: WorkItem;
}

export interface StoryProject {
  key: string;
  name: string;
  headline: string;
  headlineByOrchestrator: boolean;
  /** Segment counts for the bar: done (recent), running (incl. held), needs you, queued. */
  bar: { done: number; running: number; needsYou: number; queued: number };
  /** 24-hour sliding window counts for the 5-column Queue badge strip. */
  counts: ScoreboardCounts;
  /** 24-hour sliding window items by category for the Scoreboard dialog. */
  scoreboard: ScoreboardBuckets;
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
  /** The machine as the load avatar shows it; null for the unassigned group. */
  machine: SpinnerMachine | null;
  headline: string;
  headlineByOrchestrator: boolean;
  bar: { done: number; running: number; needsYou: number; queued: number };
  counts: ScoreboardCounts;
  scoreboard: ScoreboardBuckets;
  total: number;
  summary: string;
  inFlight: StoryLine[];
  queued: StoryLine[];
  done: StoryLine[];
}

export type StoryGroup = StoryProject | StoryMachine;

export type QueueView = 'project' | 'machine';

export const UNASSIGNED_KEY = 'machine:none';
export const UNASSIGNED_NAME = 'No machine yet';

export interface StoryInputs {
  groups: readonly ProjectGroup[];
  /** Mode-UI items by id (control label, terminals, finished time). */
  items: Record<string, WorkItem>;
  /** Every mode-UI item (for live terminals, which aren't queue items). */
  allItems: readonly WorkItem[];
  workers: Record<string, Worker>;
  load: Record<string, WorkerLoad>;
  now: number;
  /** Start of today: the bar's "done" counts what finished today. */
  today: number;
  /** A terminal's activity (task:<id>): working while a command runs, else at its prompt. */
  terminalActivity?: (taskId: string) => SessionActivity | undefined;
  /** A session's stall record by "chat:<id>" / "task:<id>" (stall handling). */
  stallOf?: (key: string) => SessionStall | undefined;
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
  return [spinnerMachine(w.name, w.status === 'online' ? inp.load[w.id] : null, w.os)];
}

function doneAt(it: ActivityItem, mi: WorkItem | undefined, inp: StoryInputs): number {
  if (it.alive && it.activity.source !== 'status') {
    const raw = Date.parse(it.activity.since || it.activity.at || mi?.finishedAt || it.createdAt || '') || 0;
    if (!raw) return 0;
    const w = it.workerId ? inp.workers[it.workerId] : undefined;
    const skew = it.activity.source !== 'hub' && w?.clock_skew_ms ? w.clock_skew_ms : 0;
    return raw - skew;
  }
  return Date.parse(mi?.finishedAt || it.activity.since || it.activity.at || it.createdAt || '') || 0;
}

/** A session that still exists but whose turn (or task step) ended: holds done for 1 min, then idle. */
function isIdle(it: ActivityItem): boolean {
  return it.bucket === 'done' && it.alive;
}

function lineFor(it: ActivityItem, project: string, inp: StoryInputs): StoryLine {
  const mi = inp.items[it.id];
  const activeSubs = activeSubagentJobs(it.activity);
  const aliveDone = isIdle(it) && activeSubs.length === 0;
  let state = spinnerStateOf(it.activity, mi?.control);
  const at = doneAt(it, mi, inp);
  const age = at > 0 ? Math.max(0, inp.now - at) : Infinity;
  let doneFading = false;
  let doneUntil: number | undefined;
  let opacity = 1;

  if (aliveDone) {
    const holdEligible = (state === 'done' || state === 'idle') && it.activity.state === 'done' && it.activity.label !== ACTIVITY_READY_LABEL && at > 0;
    if (holdEligible && age < DONE_HOLD_MS) {
      state = 'done';
      doneUntil = at + DONE_HOLD_MS;
    } else if (holdEligible && age < DONE_HOLD_MS + DONE_FADE_OUT_MS) {
      state = 'done';
      doneFading = true;
      doneUntil = at + DONE_HOLD_MS + DONE_FADE_OUT_MS;
    } else if (state === 'done' || state === 'error') {
      state = 'idle';
    }
  } else if (it.bucket === 'done' && activeSubs.length === 0) {
    if (age < DONE_HOLD_MS) {
      opacity = 1;
      if (at > 0) doneUntil = at + DONE_HOLD_MS;
    } else {
      const fadeSpan = Math.max(1, DONE_FADE_MS - DONE_HOLD_MS);
      opacity = Math.max(0.35, 0.75 - (0.4 * (age - DONE_HOLD_MS)) / fadeSpan);
    }
  }

  const tps = it.activity.state === 'speaking' ? it.activity.tokens_per_sec : undefined;
  const settlement = (it.settlement ?? '').trim();
  const stopLabel = it.activity.label && it.activity.label !== ACTIVITY_READY_LABEL ? it.activity.label : '';
  let now = it.now;
  let nowTitle = it.nowTitle;
  let nowTooltipTitle: string | undefined;
  let nowWrap: boolean | undefined;

  if (state === 'done' && settlement) {
    if (it.nowSource !== 'orchestrator') {
      const preview = settlement.replace(/\s+/g, ' ').trim();
      now = `${stopLabel || 'Done'} · ${preview}`;
    }
    nowTitle = settlement;
    nowTooltipTitle = stopLabel || 'Done';
    nowWrap = true;
  } else if (state === 'queued' && !it.workerId && it.nowSource !== 'orchestrator') {
    now = it.activity.label || 'Waiting for a machine';
  } else if (it.nowSource !== 'orchestrator' && it.nowSource !== 'activity') {
    now = activityPhrase(state, tps, it.activity.summary || it.activity.label, at > 0 ? inp.now - at : 0) || now;
  }

  const detail = spinnerDetailOf(it.activity);
  if (it.nowSource !== 'orchestrator') now = withDetail(now, state, detail);
  if (it.nowSource !== 'orchestrator' && (state === 'thinking' || state === 'working')) {
    const sinceMs = Date.parse(it.activity.since || '') || 0;
    const elapsed = sinceMs > 0 ? formatElapsed(inp.now - sinceMs) : '';
    if (elapsed && now) now = `${now} · ${elapsed}`;
  }
  // A quiet, waiting, interrupted or stalled session says so (the same line as the board).
  const stall = inp.stallOf?.(`${it.kind}:${it.id}`);
  const stallLine = sessionStallLine(stall, inp.now);
  if (stallLine) {
    now = stallLine;
    nowTitle = stall?.facts || stallLine;
    nowWrap = undefined;
  }
  const machines = machinesFor(it.workerId, inp);
  const agent = it.agent || mi?.agent || '';
  const subChildren: StoryLine[] | undefined = activeSubs.length
    ? activeSubs.map((j) => {
        const subState = subagentStateOfJob(j.state);
        const startMs = Date.parse(j.started_at || j.since || '') || 0;
        const elapsed = startMs > 0 ? formatElapsed(inp.now - startMs) : '';
        const baseNow = j.label || SPINNER_WORDS[subState];
        const subNow = elapsed ? `${baseNow} · ${elapsed}` : baseNow;
        const title = j.title || (j.agent_type ? `${j.agent_type} sub-agent` : 'Sub-agent');
        return {
          key: `${it.kind}:${it.id}:sub:${j.id}`,
          id: it.id,
          sid: it.sid,
          kind: it.kind,
          title,
          now: subNow,
          nowTitle: j.label || title,
          nowByOrchestrator: false,
          state: subState,
          doneFading: false,
          settled: false,
          coarse: false,
          agent,
          workerId: it.workerId || '',
          project,
          machines,
          detail: null,
          opacity: 1,
          observed: it.observed,
          terminal: false,
          subagentJobId: j.id,
          item: mi,
        };
      })
    : undefined;
  return {
    key: `${it.kind}:${it.id}`,
    id: it.id,
    sid: it.sid,
    kind: it.kind,
    title: it.title,
    untitled: !!it.untitled,
    createdAt: it.createdAt || mi?.createdAt || '',
    now,
    nowTitle,
    nowTooltipTitle,
    nowWrap,
    nowByOrchestrator: it.nowSource === 'orchestrator',
    state,
    doneFading,
    settled: aliveDone && (state === 'done' || state === 'idle'),
    doneUntil,
    coarse: !!it.activity.coarse && it.observed,
    tps: it.activity.state === 'speaking' ? it.activity.tokens_per_sec : undefined,
    agent,
    workerId: it.workerId || '',
    project,
    machines,
    detail,
    opacity,
    observed: it.observed,
    terminal: false,
    parentTaskId: mi?.parentTaskId,
    children: subChildren,
    item: mi,
  };
}

export function terminalLine(mi: WorkItem, inp: StoryInputs): StoryLine {
  const you = mi.control === 'YOU';
  const t = terminalState(mi, inp.terminalActivity?.(mi.id));
  return {
    key: `task:${mi.id}`,
    id: mi.id,
    sid: mi.sid,
    kind: 'task',
    title: mi.title,
    now: t.now,
    nowByOrchestrator: false,
    state: t.state,
    doneFading: false,
    settled: t.state === 'idle',
    coarse: !you,
    agent: 'terminal',
    workerId: mi.workerId || '',
    project: 'Terminal',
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

/**
 * Nest real transcript-backed child sessions under their parent row when the parent is
 * present in `lines`. Cycles or missing parents fall back to top-level rows.
 */
export function nestChildLines(lines: readonly StoryLine[]): StoryLine[] {
  if (lines.length < 2) return [...lines];
  const byTaskId = new Map<string, StoryLine>();
  const cloned = lines.map((l) => {
    const subOnly = l.children?.filter((c) => !!c.subagentJobId);
    const copy: StoryLine = { ...l, children: subOnly?.length ? subOnly : undefined };
    if (copy.kind === 'task') byTaskId.set(copy.id, copy);
    return copy;
  });
  const nested = new Set<StoryLine>();
  for (const l of cloned) {
    if (!l.parentTaskId || l.parentTaskId === l.id) continue;
    const parent = byTaskId.get(l.parentTaskId);
    if (!parent) continue;
    // Guard against cycles (walk up parent chain).
    let cur: StoryLine | undefined = parent;
    let cyclic = false;
    for (let depth = 0; depth < 16 && cur?.parentTaskId; depth++) {
      if (cur.parentTaskId === l.id) {
        cyclic = true;
        break;
      }
      cur = byTaskId.get(cur.parentTaskId);
    }
    if (cyclic) continue;
    if (!parent.children) parent.children = [];
    parent.children.push(l);
    nested.add(l);
  }
  return cloned.filter((l) => !nested.has(l));
}

function flattenLines(lines: readonly StoryLine[]): StoryLine[] {
  const out: StoryLine[] = [];
  const visit = (list: readonly StoryLine[]) => {
    for (const l of list) {
      if (l.subagentJobId) continue;
      out.push(l);
      if (l.children?.length) visit(l.children);
    }
  };
  visit(lines);
  return out;
}

function scoreboardItemFromLine(l: StoryLine, category: ScoreboardCategory, atMs: number): ScoreboardItem {
  const m = l.machines[0];
  return {
    key: l.key,
    id: l.id,
    sid: l.sid,
    kind: l.kind,
    category,
    title: l.title,
    untitled: l.untitled,
    detail: l.nowTitle || l.now || '',
    state: l.state,
    agent: l.agent,
    workerId: l.workerId,
    machine: m?.name || l.item?.machine || '',
    os: m?.os,
    project: l.project,
    atMs,
    item: l.item,
  };
}

function itemTimestampMs(it: ActivityItem, mi: WorkItem | undefined, inp: StoryInputs): number {
  const d = doneAt(it, mi, inp);
  if (d > 0) return d;
  return Date.parse(it.activity.at || it.activity.since || mi?.updatedAt || it.createdAt || '') || inp.now;
}

/** The story for every project with something in flight, queued or just done. */
export function buildStory(inp: StoryInputs): StoryProject[] {
  const out: StoryProject[] = [];
  let other: StoryProject | null = null;
  const windowStart = inp.now - SCOREBOARD_WINDOW_MS;
  for (const g of inp.groups) {
    const inFlight: StoryLine[] = [];
    const queued: StoryLine[] = [];
    const done: StoryLine[] = [];
    const scoreboard = emptyScoreboard();
    const atByKey = new Map<string, number>();
    let doneToday = 0;
    const doneByWorker: Record<string, number> = {};
    for (const it of g.items) {
      if (inp.items[it.id]?.sessionKind === 'terminal') continue;
      const mi = inp.items[it.id];
      const ts = itemTimestampMs(it, mi, inp);
      atByKey.set(`${it.kind}:${it.id}`, ts);
      if (isIdle(it)) {
        // Still open, between turns (or running background sub-agents): listed for as long as the session exists.
        inFlight.push(lineFor(it, g.name, inp));
        continue;
      }
      if (it.bucket === 'done') {
        const at = doneAt(it, mi, inp);
        // Shells or sub-agents still running after the end keep the line until they exit.
        const hasSubs = activeSubagentJobs(it.activity).length > 0;
        const running = (it.activity.shells ?? 0) > 0 || hasSubs;
        // Any non-observed finished task or closed chat within the sliding 24h window enters the Done scoreboard.
        if (at >= windowStart && !it.observed) {
          const doneLine = lineFor(it, g.name, inp);
          scoreboard.done.push(scoreboardItemFromLine(doneLine, 'done', at));
        }
        if (hasSubs) {
          inFlight.push(lineFor(it, g.name, inp));
          continue;
        }
        // A closed/dormant chat belongs in History, not Queue (unless its shells are still running).
        if (it.kind === 'chat') {
          if (running) done.push(lineFor(it, g.name, inp));
          continue;
        }
        // Only work Syre ran counts toward the bar (an idle observed session isn't "done").
        if (at >= inp.today && !it.observed) {
          doneToday++;
          doneByWorker[it.workerId || ''] = (doneByWorker[it.workerId || ''] ?? 0) + 1;
        }
        if ((inp.now - at < DONE_FADE_MS || running) && !it.observed) done.push(lineFor(it, g.name, inp));
        continue;
      }
      if (it.bucket === 'queued') {
        const qLine = lineFor(it, g.name, inp);
        queued.push(qLine);
        scoreboard.queued.push(scoreboardItemFromLine(qLine, 'queued', Date.parse(it.createdAt || mi?.createdAt || '') || ts));
      } else {
        inFlight.push(lineFor(it, g.name, inp));
      }
    }
    if (!inFlight.length && !queued.length && !done.length) continue;
    const nestedInFlight = nestChildLines(inFlight);
    for (const l of nestedInFlight) {
      const ts = atByKey.get(l.key) ?? inp.now;
      if (l.state === 'asking') scoreboard.needsYou.push(scoreboardItemFromLine(l, 'needsYou', ts));
      else if (l.settled || l.state === 'idle') scoreboard.idle.push(scoreboardItemFromLine(l, 'idle', ts));
      else scoreboard.active.push(scoreboardItemFromLine(l, 'active', ts));
    }
    for (const cat of SCOREBOARD_CATEGORIES) {
      scoreboard[cat.id].sort((a, b) => b.atMs - a.atMs || a.id.localeCompare(b.id));
    }
    const counts = countsFromScoreboard(scoreboard);
    const needsYou = counts.needsYou;
    const idle = counts.idle;
    const p: StoryProject = {
      key: g.key,
      name: g.name,
      headline: g.headlineSource === 'counts' ? '' : g.headline,
      headlineByOrchestrator: g.headlineSource === 'orchestrator',
      bar: { done: doneToday, running: nestedInFlight.length - needsYou - idle, needsYou, queued: queued.length },
      counts,
      scoreboard,
      total: 0,
      summary: '',
      inFlight: nestedInFlight,
      queued,
      done,
      doneByWorker,
    };
    if (g.key === OTHER_WORK_KEY) other = p;
    else out.push(p);
  }

  if (other) {
    if (!other.headlineByOrchestrator) other.headline = 'Sessions you started yourself';
    out.push(other);
  }

  assignNewSessionLabels(out);

  for (const p of out) {
    const b = p.bar;
    p.total = b.done + b.running + b.needsYou + b.queued;
    const active = p.inFlight.filter((l) => !l.settled && l.state !== 'idle');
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

/**
 * Numbers visible untitled sessions across the Work Queue in creation order:
 * "New session", "New session 2", "New session 3", etc., and keeps scoreboard entries
 * in sync so Machine view and the Scoreboard dialog show the exact same labels.
 */
export function assignNewSessionLabels(projects: readonly StoryProject[]): void {
  const untitled: StoryLine[] = [];
  const visit = (list: readonly StoryLine[]) => {
    for (const l of list) {
      if (l.subagentJobId) continue;
      if (l.untitled) untitled.push(l);
      if (l.children?.length) visit(l.children);
    }
  };
  for (const p of projects) {
    visit(p.inFlight);
    visit(p.queued);
  }
  if (untitled.length === 0) return;
  untitled.sort((a, b) => {
    const ta = Date.parse(a.createdAt || '') || 0;
    const tb = Date.parse(b.createdAt || '') || 0;
    return ta - tb || a.id.localeCompare(b.id);
  });
  const byKey = new Map<string, string>();
  untitled.forEach((l, idx) => {
    const label = newSessionLabel(idx + 1);
    l.title = label;
    byKey.set(l.key, label);
  });
  for (const p of projects) {
    for (const cat of SCOREBOARD_CATEGORIES) {
      for (const item of p.scoreboard[cat.id]) {
        const label = byKey.get(item.key);
        if (label) item.title = label;
      }
    }
  }
}

function barOf(inFlight: StoryLine[], queued: number, done: number): StoryProject['bar'] {
  const needsYou = inFlight.filter((l) => l.state === 'asking').length;
  const idle = inFlight.filter((l) => l.settled || l.state === 'idle').length;
  return { done, running: inFlight.length - needsYou - idle, needsYou, queued };
}

/** "3 in flight · 2 queued · 1 needs you · 2 done today" */
function machineSummary(m: StoryMachine): string {
  const active = m.inFlight.filter((l) => !l.settled && l.state !== 'idle').length;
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
 * the same items. Unplaced work (queued, orchestrator-run) goes in a last "No machine yet"
 * group; observed sessions and terminals sit under the machine they run on.
 */
export function buildMachineStory(projects: readonly StoryProject[], inp: Pick<StoryInputs, 'workers' | 'load'>): StoryMachine[] {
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
      machine: w ? spinnerMachine(w.name, w.status === 'online' ? inp.load[w.id] : null, w.os) : null,
      headline: '',
      headlineByOrchestrator: false,
      bar: { done: 0, running: 0, needsYou: 0, queued: 0 },
      counts: { needsYou: 0, active: 0, queued: 0, idle: 0, done: 0 },
      scoreboard: emptyScoreboard(),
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
    for (const l of flattenLines(p.inFlight)) group(l.workerId).inFlight.push(l);
    for (const l of p.queued) group(l.workerId).queued.push(l);
    for (const l of p.done) group(l.workerId).done.push(l);
    for (const cat of SCOREBOARD_CATEGORIES) {
      for (const s of p.scoreboard[cat.id]) group(s.workerId).scoreboard[cat.id].push(s);
    }
    for (const [w, n] of Object.entries(p.doneByWorker)) doneBy.set(w, (doneBy.get(w) ?? 0) + n);
  }
  return [...by.entries()].sort(([ak, a], [bk, b]) => (ak ? 0 : 1) - (bk ? 0 : 1) || a.name.localeCompare(b.name)).map(([k, m]) => {
    m.inFlight = nestChildLines(m.inFlight);
    for (const cat of SCOREBOARD_CATEGORIES) {
      m.scoreboard[cat.id].sort((a, b) => b.atMs - a.atMs || a.id.localeCompare(b.id));
    }
    m.counts = countsFromScoreboard(m.scoreboard);
    m.bar = barOf(m.inFlight, m.queued.length, doneBy.get(k) ?? 0);
    const b = m.bar;
    m.total = b.done + b.running + b.needsYou + b.queued;
    m.summary = machineSummary(m);
    return m;
  });
}

/** Earliest epoch ms when any visible row crosses its done-hold or fade-out deadline; null if none. */
export function nextStoryTransitionAt(groups: readonly StoryGroup[]): number | null {
  let next: number | null = null;
  const check = (list: readonly StoryLine[]) => {
    for (const l of list) {
      if (l.doneUntil != null && (next === null || l.doneUntil < next)) next = l.doneUntil;
      if (l.children?.length) check(l.children);
    }
  };
  for (const g of groups) {
    check(g.inFlight);
    check(g.done);
  }
  return next;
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
 * Multi-line tooltip for the OS icon in Queue:
 *   Daybreak · Antigravity
 *   Load: light · Active: 1
 *   Mem: 12 GiB free · CPU: 82% free
 *
 * WorkerMetrics.cpu_percent is already normalized 0..100 across all cores, so
 * 0% free means all cores are maxed out.
 */
export function formatMachineOsTooltip(
  worker: Worker | undefined,
  load: WorkerLoad | undefined,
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
  const loadWord = load ? loadLevelOf(load.score) : 'unknown';
  const lines = [`Load: ${loadWord} · Active: ${activeSlots}`];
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

export interface UpNextWaitBadge {
  label: string;
  tone: 'amber' | 'muted';
  title: string;
}

/** Formats predicted placement for an Up next conveyor-belt row: "daybreak · Claude · opus". */
export function formatPredictedPlacement(item: Pick<QueueItem, 'predicted_machine' | 'predicted_agent' | 'predicted_model' | 'predicted_effort'>): string {
  const parts: string[] = [];
  if (item.predicted_machine) parts.push(item.predicted_machine);
  if (item.predicted_agent) parts.push(agentDisplayName(item.predicted_agent) || item.predicted_agent);
  if (item.predicted_model) {
    parts.push(item.predicted_effort ? `${item.predicted_model} (${item.predicted_effort})` : item.predicted_model);
  } else if (item.predicted_effort) {
    parts.push(item.predicted_effort);
  }
  return parts.join(' · ');
}

/** Formats the held or wait-reason indicator for an Up next row (null when ready to pick up). */
export function formatWaitBadge(item: Pick<QueueItem, 'held' | 'wait_reason' | 'wait_detail' | 'resets_at'>): UpNextWaitBadge | null {
  if (item.held || item.wait_reason === 'held') {
    return { label: 'Held', tone: 'amber', title: item.wait_detail || 'Held before scheduler pickup' };
  }
  switch (item.wait_reason) {
    case 'wait_for_reset':
      return { label: 'Waiting for reset', tone: 'amber', title: item.wait_detail || 'Waiting for usage window reset' };
    case 'fleet_paused':
      return { label: 'Fleet paused', tone: 'muted', title: 'Fleet autopilot is paused' };
    case 'autopilot_paused':
      return { label: 'Autopilot paused', tone: 'muted', title: 'Project autopilot is paused' };
    case 'no_eligible_machine':
      return { label: 'No eligible machine', tone: 'amber', title: item.wait_detail || 'No online machine satisfies constraints' };
    default:
      return null;
  }
}
