import { ActivityNode, NodeKind, OTHER_WORK_KEY, ProjectGroup, SubagentState, WorkItem as ActivityItem, WorkerLoad, activeAgentNodes, agentStateOfNode, isNodeFinished, shellCounts } from '../../core/models/activity.models';
import { childrenByParent } from '../../shared/node-tree';
import { QueueItem, Worker } from '../../core/models/syre.models';
import { ACTIVITY_READY_LABEL, SessionActivity, SessionStall } from '../../core/models/activity.models';
import { loadLevelOf, newSessionLabel } from '../../core/state/activity-logic';
import { WorkItem, sessionStallLine } from '../../core/state/work-logic';
import { SPINNER_WORDS, SpinnerDetail, SpinnerMachine, SpinnerState, activityPhrase, agentDisplayName, epochMs, formatElapsed, spinnerDetailOf, spinnerMachine, spinnerStateOf, withDetail } from '../../shared/spinner-logic';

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
  /** True when the title is a raw command line (renders in monospace). */
  titleMono?: boolean;
  /** True when the session has no real title yet (renders as italic "New session"). */
  untitled?: boolean;
  /** Creation timestamp (ISO), used to number multiple untitled "New session" rows deterministically. */
  createdAt?: string;
  /** The session its conversation went on in, while it is listed (claude moved it to a background session). */
  continuedIn?: WorkItem;
  now: string;
  /** True when the second line is a raw command line (renders in monospace). */
  nowMono?: boolean;
  /** The full tool line (working) or last settlement paragraph (done) for hover tooltip. */
  nowTitle?: string;
  /** Optional bold header for the now hover tooltip (e.g. "Done" on settlement tooltips). */
  nowTooltipTitle?: string;
  /** Wrap the now tooltip as prose instead of single-line ellipsis truncation. */
  nowWrap?: boolean;
  /** The narration line was written by the orchestrator. */
  nowByOrchestrator: boolean;
  /** True when the row is showing a stall/quiet notice that overrides the collapsed summary. */
  stalled?: boolean;
  /** Elapsed duration shown right-justified at the end of the row ("3m", "1h 4m"). */
  elapsed?: string;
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
  /** The hub task this session's task was dispatched under (its row is that task's child). */
  parentTaskId?: string;
  /** A node of the session's ownership tree (activity.nodes): its id and kind. Absent on a session's own row. */
  nodeId?: string;
  nodeKind?: NodeKind;
  /**
   * Everything that hangs under this row, rendered with the same recursive row, smaller
   * and indented, grouped by `childSections`: the session's sub-agents, agents, shells and
   * servers (by the tree syred sent) and the hub tasks dispatched under it. A row with
   * children starts collapsed.
   */
  children?: StoryLine[];
  /** Everything under it, recursively, shown while it is collapsed: "2 agents · 3 shells". */
  childSummary?: string;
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
  const activeSubs = activeAgentNodes(it.activity);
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
  let elapsed = '';
  if (it.nowSource !== 'orchestrator' && (state === 'thinking' || state === 'working' || state === 'waiting')) {
    const sinceMs = epochMs(it.activity.since);
    elapsed = sinceMs > 0 ? formatElapsed(inp.now - sinceMs) : '';
  }
  // An idle session whose conversation went on elsewhere says where.
  const continuedIn = it.continuedInId ? inp.items[it.continuedInId] : undefined;
  if (it.continuedInId && (state === 'idle' || state === 'done')) {
    now = continuedIn ? `continued in “${continuedIn.title}”` : 'continued in a background session';
    nowTitle = undefined;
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
  const base: NodeLineBase = { it, mi, project, machines, agent, now: inp.now, keyPrefix: `${it.kind}:${it.id}` };
  const nodeChildren = nodeLines(base, childrenByParent(it.activity.nodes ?? []), '');
  const childSummary = nodeChildren.length ? childSummaryOf(nodeChildren) : undefined;
  if (it.nowSource !== 'orchestrator' && !stallLine && !childSummary) {
    now = withDetail(now, state, detail);
  }
  return {
    key: `${it.kind}:${it.id}`,
    id: it.id,
    sid: it.sid,
    kind: it.kind,
    title: it.title,
    untitled: !!it.untitled,
    createdAt: it.createdAt || mi?.createdAt || '',
    continuedIn,
    now,
    nowTitle,
    nowTooltipTitle,
    nowWrap,
    nowByOrchestrator: it.nowSource === 'orchestrator',
    stalled: !!stallLine,
    elapsed: elapsed || undefined,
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
    children: nodeChildren.length ? nodeChildren : undefined,
    childSummary,
    item: mi,
  };
}

/** What every node line of one session shares. */
interface NodeLineBase {
  it: ActivityItem;
  mi: WorkItem | undefined;
  project: string;
  machines: SpinnerMachine[];
  agent: string;
  now: number;
  keyPrefix: string;
}

/** A node's ring: an agent's live state, a shell running a command or idle. */
function nodeSpinnerState(n: ActivityNode): SpinnerState {
  if (isNodeFinished(n)) return n.state === 'done' ? 'done' : 'error';
  switch (n.kind) {
    case 'subagent':
    case 'agent':
      return n.state === 'idle' || n.state === 'running' ? (n.state === 'idle' ? 'idle' : 'working') : agentStateOfNode(n.state);
    case 'shell':
      return n.state === 'running' ? 'working' : 'idle';
    case 'server':
      return 'idle';
  }
}

function nodeTitle(n: ActivityNode): string {
  switch (n.kind) {
    case 'subagent':
      return n.title || (n.agent_type ? `${n.agent_type} sub-agent` : 'Sub-agent');
    case 'agent':
      return n.title || agentDisplayName(n.agent ?? '') || n.agent || 'Agent';
    case 'shell':
    case 'server':
      return n.summary || n.command || (n.kind === 'server' ? 'Server' : 'Shell');
  }
}

/** Builds the orbiting sub-agents and shell badge detail for a sub-agent's own children. */
function childSpinnerDetail(children: readonly StoryLine[]): SpinnerDetail | null {
  let shells = 0;
  let shellsBusy = 0;
  const subs: SubagentState[] = [];
  const walk = (list: readonly StoryLine[]) => {
    for (const c of list) {
      if (c.nodeKind === 'shell') {
        shells++;
        if (c.state === 'working') shellsBusy++;
      } else if (c.nodeKind === 'subagent' || c.nodeKind === 'agent') {
        if (c.state === 'thinking' || c.state === 'working' || c.state === 'speaking' || c.state === 'asking') {
          subs.push(c.state);
        }
      }
      if (c.children?.length) walk(c.children);
    }
  };
  walk(children);
  return shells || subs.length ? { shells, shellsBusy, subs } : null;
}

/**
 * The lines of a session's tree under parent ('' for the session's row), in the order
 * syred sent them, each with its own children. Running nodes only (a finished one is in
 * the chat's jobs dock).
 */
function nodeLines(b: NodeLineBase, kids: Map<string, ActivityNode[]>, parent: string): StoryLine[] {
  const out: StoryLine[] = [];
  for (const n of kids.get(parent) ?? []) {
    if (isNodeFinished(n)) continue;
    const state = nodeSpinnerState(n);
    const startMs = epochMs(n.started_at);
    const elapsed = startMs > 0 && n.kind !== 'server' ? formatElapsed(b.now - startMs) : ''; // never an age from no start
    const title = nodeTitle(n);
    const proc = n.kind === 'shell' || n.kind === 'server';
    const titleMono = proc && !n.summary && !!n.command;
    let now: string;
    switch (n.kind) {
      case 'subagent':
      case 'agent':
        now = n.label || (n.state === 'idle' ? 'idle' : SPINNER_WORDS[agentStateOfNode(n.state)]);
        break;
      case 'shell':
        now = n.dangling
          ? 'left running'
          : n.state === 'running'
            ? n.summary
              ? (n.command ?? '')
              : ''
            : 'idle';
        break;
      case 'server':
        now = n.dangling ? 'left running' : n.summary ? (n.command ?? '') : '';
        break;
    }
    const nowMono = proc && !!n.command && now === n.command;
    const children = nodeLines(b, kids, n.id);
    const line: StoryLine = {
      key: `${b.keyPrefix}:node:${n.id}`,
      id: b.it.id,
      sid: b.it.sid,
      kind: b.it.kind,
      title,
      titleMono: titleMono || undefined,
      now,
      nowMono: nowMono || undefined,
      elapsed: elapsed || undefined,
      nowTitle: n.label || n.command || title,
      nowByOrchestrator: false,
      state,
      doneFading: false,
      settled: false,
      coarse: false,
      agent: n.kind === 'agent' ? n.agent || b.agent : b.agent,
      workerId: b.it.workerId || '',
      project: b.project,
      machines: b.machines,
      detail: children.length ? childSpinnerDetail(children) : null,
      opacity: 1,
      observed: b.it.observed,
      terminal: false,
      nodeId: n.id,
      nodeKind: n.kind,
      children: children.length ? children : undefined,
      childSummary: children.length ? childSummaryOf(children) : undefined,
      item: b.mi,
    };
    out.push(line);
  }
  return out;
}

/** "2 agents · 3 shells · 2 servers": recursive summary of everything hanging under a row. */
export function childSummaryOf(children: readonly StoryLine[]): string {
  let agents = 0;
  let shells = 0;
  let servers = 0;
  let tasks = 0;
  const walk = (list: readonly StoryLine[]) => {
    for (const c of list) {
      switch (c.nodeKind) {
        case 'subagent':
        case 'agent':
          agents++;
          break;
        case 'shell':
          shells++;
          break;
        case 'server':
          servers++;
          break;
        case undefined:
          tasks++;
          break;
      }
      if (c.children?.length) walk(c.children);
    }
  };
  walk(children);
  const parts: string[] = [];
  if (agents) parts.push(`${agents} ${agents === 1 ? 'agent' : 'agents'}`);
  if (shells) parts.push(`${shells} ${shells === 1 ? 'shell' : 'shells'}`);
  if (tasks) parts.push(`${tasks} ${tasks === 1 ? 'task' : 'tasks'}`);
  if (servers) parts.push(`${servers} ${servers === 1 ? 'server' : 'servers'}`);
  return parts.join(' · ');
}

/**
 * A row's second line: what it does, or, while its children are collapsed, what hangs
 * under it ("1 agent · 2 shells"), unless the orchestrator wrote the line or the session
 * stalled (both say more than the counts).
 */
export function lineSubtitle(l: StoryLine, collapsed: boolean): string {
  if (collapsed && l.children?.length && l.childSummary && !l.nowByOrchestrator && !l.stalled) {
    return l.childSummary;
  }
  return l.now;
}

/** The headed groups a row's children are listed in, in this order. */
export type ChildSectionId = 'agents' | 'tasks' | 'shells' | 'servers';

export interface ChildSection {
  id: ChildSectionId;
  label: string;
  lines: StoryLine[];
}

const CHILD_SECTIONS: readonly { id: ChildSectionId; label: string }[] = [
  { id: 'agents', label: 'Sub-agents' },
  { id: 'tasks', label: 'Tasks' },
  { id: 'shells', label: 'Shells' },
  { id: 'servers', label: 'Servers' },
];

function childSectionOf(l: StoryLine): ChildSectionId {
  switch (l.nodeKind) {
    case 'subagent':
    case 'agent':
      return 'agents';
    case 'shell':
      return 'shells';
    case 'server':
      return 'servers';
    case undefined:
      return 'tasks'; // a hub task dispatched under the row
  }
}

/** A row's children by section (empty sections left out), each in the order syred sent them. */
export function childSections(children: readonly StoryLine[]): ChildSection[] {
  const by = new Map<ChildSectionId, StoryLine[]>();
  for (const c of children) {
    const id = childSectionOf(c);
    const list = by.get(id);
    if (list) list.push(c);
    else by.set(id, [c]);
  }
  return CHILD_SECTIONS.flatMap(({ id, label }) => {
    const lines = by.get(id);
    return lines ? [{ id, label, lines }] : [];
  });
}

/**
 * The keys of the rows on show, in display order: each line, then, when its children are
 * open, theirs by section, recursively (what the Work Queue's motion follows).
 */
export function shownLineKeys(lines: readonly StoryLine[], collapsed: (l: StoryLine) => boolean): string[] {
  const out: string[] = [];
  const walk = (list: readonly StoryLine[]) => {
    for (const l of list) {
      out.push(l.key);
      if (l.children?.length && !collapsed(l)) {
        for (const sec of childSections(l.children)) walk(sec.lines);
      }
    }
  };
  walk(lines);
  return out;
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

/** A story list a line sits in, for nestTasks. */
interface ListedLine {
  line: StoryLine;
  list: StoryLine[];
}

/**
 * Hub tasks dispatched under another task hang under its row, wherever they are listed
 * (in flight, queued or done, in any project): a row with a parent is never at the top.
 * A parent not listed is brought in (its own row, in the child's list) so its children
 * have a place; a child whose parent Syre doesn't know at all is not shown (an error).
 */
export function nestTasks(lists: readonly StoryLine[][], inp: StoryInputs): void {
  const byTask = new Map<string, ListedLine>();
  for (const list of lists) {
    for (const line of list) if (line.kind === 'task') byTask.set(line.id, { line, list });
  }
  const children = new Map<string, StoryLine[]>();
  const nested = new Set<StoryLine>();
  const findItem = (id: string): { it: ActivityItem; group: string } | null => {
    for (const g of inp.groups) {
      const it = g.items.find((x) => x.kind === 'task' && x.id === id);
      if (it) return { it, group: g.name };
    }
    return null;
  };
  const parentLine = (child: ListedLine): ListedLine | null => {
    const id = child.line.parentTaskId!;
    const have = byTask.get(id);
    if (have) return have;
    const found = findItem(id);
    if (!found) return null;
    const made: ListedLine = { line: lineFor(found.it, found.group, inp), list: child.list };
    child.list.push(made.line);
    byTask.set(id, made);
    return made;
  };
  for (const entry of [...byTask.values()]) {
    const l = entry.line;
    if (!l.parentTaskId || l.parentTaskId === l.id) continue;
    // A cycle of parent links has no top: show it where it is.
    let cur: string | undefined = l.parentTaskId;
    let cyclic = false;
    for (let depth = 0; depth < 32 && cur; depth++) {
      if (cur === l.id) {
        cyclic = true;
        break;
      }
      cur = byTask.get(cur)?.line.parentTaskId ?? inp.items[cur]?.parentTaskId;
    }
    if (cyclic) continue;
    const parent = parentLine(entry);
    nested.add(l);
    if (!parent) {
      console.error('Work queue: a task whose parent task is unknown was not shown', l.id, l.parentTaskId);
      continue;
    }
    const kids = children.get(parent.line.key) ?? [];
    kids.push(l);
    children.set(parent.line.key, kids);
  }
  for (const list of lists) {
    for (let i = list.length - 1; i >= 0; i--) if (nested.has(list[i])) list.splice(i, 1);
  }
  const attach = (line: StoryLine) => {
    const kids = children.get(line.key);
    if (kids?.length) {
      line.children = [...(line.children ?? []), ...kids];
      line.childSummary = childSummaryOf(line.children);
    }
    for (const c of line.children ?? []) attach(c);
  };
  for (const list of lists) for (const l of list) attach(l);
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
  const atByKey = new Map<string, number>();
  for (const g of inp.groups) {
    const inFlight: StoryLine[] = [];
    const queued: StoryLine[] = [];
    const done: StoryLine[] = [];
    const scoreboard = emptyScoreboard();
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
        const hasSubs = activeAgentNodes(it.activity).length > 0;
        const running = shellCounts(it.activity).shells > 0 || hasSubs;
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
    const p: StoryProject = {
      key: g.key,
      name: g.name,
      headline: g.headlineSource === 'counts' ? '' : g.headline,
      headlineByOrchestrator: g.headlineSource === 'orchestrator',
      bar: { done: doneToday, running: 0, needsYou: 0, queued: 0 },
      counts: countsFromScoreboard(scoreboard),
      scoreboard,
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

  if (other) {
    if (!other.headlineByOrchestrator) other.headline = 'Sessions you started yourself';
    out.push(other);
  }

  // Tasks dispatched under another hang under its row, across projects: never at the top.
  nestTasks(
    out.flatMap((p) => [p.inFlight, p.queued, p.done]),
    inp,
  );
  for (const p of out) {
    for (const l of p.inFlight) {
      const ts = atByKey.get(l.key) ?? inp.now;
      if (l.state === 'asking') p.scoreboard.needsYou.push(scoreboardItemFromLine(l, 'needsYou', ts));
      else if (l.settled || l.state === 'idle') p.scoreboard.idle.push(scoreboardItemFromLine(l, 'idle', ts));
      else p.scoreboard.active.push(scoreboardItemFromLine(l, 'active', ts));
    }
    for (const cat of SCOREBOARD_CATEGORIES) {
      p.scoreboard[cat.id].sort((a, b) => b.atMs - a.atMs || a.id.localeCompare(b.id));
    }
    p.counts = countsFromScoreboard(p.scoreboard);
    p.bar = { done: p.bar.done, running: p.inFlight.length - p.counts.needsYou - p.counts.idle, needsYou: p.counts.needsYou, queued: p.queued.length };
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
      if (l.nodeId) continue;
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
 * The Machine view: the project story's own rows regrouped by worker (each with everything
 * under it: a child is never a row of its own here either), so both views list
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
    for (const l of p.inFlight) group(l.workerId).inFlight.push(l); // a row with its children: they go where it goes
    for (const l of p.queued) group(l.workerId).queued.push(l);
    for (const l of p.done) group(l.workerId).done.push(l);
    for (const cat of SCOREBOARD_CATEGORIES) {
      for (const s of p.scoreboard[cat.id]) group(s.workerId).scoreboard[cat.id].push(s);
    }
    for (const [w, n] of Object.entries(p.doneByWorker)) doneBy.set(w, (doneBy.get(w) ?? 0) + n);
  }
  return [...by.entries()].sort(([ak, a], [bk, b]) => (ak ? 0 : 1) - (bk ? 0 : 1) || a.name.localeCompare(b.name)).map(([k, m]) => {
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

/** "7 queued · next: Eviction policy", after the queued toggle's chevron. */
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
