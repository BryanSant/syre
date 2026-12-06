import { displayId } from '../../core/models/issue-label';
import { Project, RunDigest, Task, Issue, IssueDigestLine, IssueEdge, IssueRollup, IssueStatus, Worker } from '../../core/models/syre.models';
import { SessionActivity, SessionStall } from '../../core/models/activity.models';
import { WorkColumn, WorkItem, sessionStallLine, sessionWaitsForUser } from '../../core/state/work-logic';
import { issueInternalNote, issueLabel } from '../../core/models/issue-label';

/** Board column. Backlog is hidden until the user asks for it. */
export type BoardColumn = 'backlog' | WorkColumn;

export type SwimlaneBy = 'initiative' | 'epic' | 'project';

export const BOARD_COLUMNS: BoardColumn[] = ['backlog', 'queued', 'running', 'awaiting_decision', 'review', 'done'];

const CLOSED = new Set<IssueStatus>(['done', 'failed', 'canceled']);

export interface BoardBlocker {
  id: string;
  sid: string;
  /** The blocker's ID as people know it (issueLabel). */
  label: string;
}

/** One card on the Work board: an issue, or an ad-hoc task/chat with no issue. */
export interface BoardCard {
  id: string;
  sid: string;
  /** The ID shown on the card: an issue's external ID (issueLabel), a session's SID. */
  label: string;
  /** "Syre IA1BXB · ka" when label is an external ID. */
  labelNote?: string;
  kind: 'issue' | 'task' | 'chat';
  title: string;
  column: BoardColumn;
  priority?: string;
  /** Ready, and at least one blocker is not done. */
  blocked: boolean;
  /** Running, and every session the user has open on it waits for the user (a chat between turns, a terminal at its prompt). */
  waiting: boolean;
  /**
   * What stall handling says of its session (sessionStallLine): quiet, in a declared wait,
   * interrupted, stalled; the facts are its hover title.
   */
  stall?: string;
  stallTitle?: string;
  blockers: BoardBlocker[];
  acceptanceDone: number;
  acceptanceTotal: number;
  attempt: number;
  leaseMachine: string;
  leaseAgent: string;
  digest: string;
  projectName: string;
  laneKey: string;
  laneName: string;
  agent: string;
  machine: string;
  now: string;
  control?: WorkItem['control'];
  work?: WorkItem;
}

export interface BoardLane {
  key: string;
  name: string;
  expedite: boolean;
  rollup?: IssueRollup;
  cells: Record<BoardColumn, BoardCard[]>;
}

export interface IssueBoard {
  columns: BoardColumn[];
  lanes: BoardLane[];
}

export interface BoardInputs {
  issues: readonly Issue[];
  edges: readonly IssueEdge[];
  digests: Readonly<Record<string, IssueDigestLine>>;
  projects: readonly Project[];
  workers: Readonly<Record<string, { name?: string } | Worker>>;
  tasks: readonly Task[];
  /** Tasks and chats already turned into work items. Ones linked to an issue are dropped. */
  adHoc: readonly WorkItem[];
  /** What a task's session is doing (task:<id>), for a shell at its prompt. */
  taskActivity?: (taskId: string) => SessionActivity | undefined;
  expedited: (id: string) => boolean;
  /** The stall record of an issue's session (its leased task's chat, else its latest). */
  issueStall?: (issue: Issue) => SessionStall | undefined;
  /** The clock the quiet time runs on. */
  now?: number;
  laneBy: SwimlaneBy;
  showBacklog: boolean;
  showClosed: boolean;
}

export function isContainerKind(kind: string | undefined): boolean {
  return kind === 'initiative' || kind === 'epic';
}

/** Default swimlane: Epic once any epic exists, otherwise Project. */
export function defaultLaneBy(issues: readonly Issue[]): SwimlaneBy {
  return issues.some((t) => t.kind === 'epic') ? 'epic' : 'project';
}

export function columnForStatus(status: IssueStatus): BoardColumn {
  switch (status) {
    case 'backlog':
      return 'backlog';
    case 'ready':
      return 'queued';
    case 'running':
      return 'running';
    case 'awaiting_decision':
      return 'awaiting_decision';
    case 'review':
      return 'review';
    default:
      return 'done';
  }
}

export function digestLineFromJSON(issueId: string, raw: string | undefined): IssueDigestLine | null {
  if (!raw?.trim()) return null;
  try {
    const d = JSON.parse(raw) as RunDigest;
    if (!d || typeof d !== 'object') return null;
    return {
      issue_id: issueId,
      summary: (d.summary || d.status || '').trim(),
      agent: d.agent,
      machine: d.machine,
      attempt: d.attempt,
    };
  } catch {
    return null;
  }
}

/** A short multi-line rendering of a run digest for the detail panel. */
export function compactDigest(d: RunDigest | null | undefined): string {
  if (!d) return '';
  const head = [d.status, d.machine, d.agent, d.model].filter(Boolean).join(' · ');
  const lines = [head, d.summary?.trim(), d.interface?.trim()].filter((l): l is string => !!l);
  if (d.verify?.cmd) lines.push(`verify ${d.verify.cmd}${d.verify.exit != null ? ` (exit ${d.verify.exit})` : ''}`);
  if (d.failure?.category) lines.push(`failed: ${d.failure.category}`);
  const tail = d.failure?.tail?.filter((l) => l.trim()).at(-1);
  if (tail) lines.push(tail.trim());
  if (d.question?.text) lines.push(d.question.text.trim());
  return lines.join('\n');
}

/** Blockers whose status is not done. A missing blocker still blocks. */
export function unfinishedBlockers(issueId: string, edges: readonly IssueEdge[], byId: Readonly<Record<string, Issue>>): BoardBlocker[] {
  const out: BoardBlocker[] = [];
  for (const e of edges) {
    if (e.issue_id !== issueId) continue;
    const b = byId[e.blocked_by_id];
    if (b?.status === 'done') continue;
    out.push({ id: e.blocked_by_id, sid: b?.sid || e.blocked_by_id, label: issueLabel(b) || e.blocked_by_id });
  }
  return out;
}

/**
 * Rollup blocked count, matching the hub: awaiting_decision, or still open with a blocker
 * that is not done.
 */
export function isRollupBlocked(t: Issue, edges: readonly IssueEdge[], byId: Readonly<Record<string, Issue>>): boolean {
  if (t.status === 'awaiting_decision') return true;
  if (CLOSED.has(t.status)) return false;
  return unfinishedBlockers(t.id, edges, byId).length > 0;
}

export function rollupOf(items: readonly Issue[], edges: readonly IssueEdge[], byId: Readonly<Record<string, Issue>>, issueId = ''): IssueRollup {
  let done = 0;
  let running = 0;
  let blocked = 0;
  for (const t of items) {
    if (t.status === 'done') done++;
    if (t.status === 'running') running++;
    if (isRollupBlocked(t, edges, byId)) blocked++;
  }
  return { issue_id: issueId, total: items.length, done, running, blocked };
}

/** Non-container descendants of a container, the same set the rollup endpoint counts. */
export function descendantWorkIssues(containerId: string, issues: readonly Issue[]): Issue[] {
  const children = new Map<string, Issue[]>();
  for (const t of issues) {
    if (!t.parent_id) continue;
    const list = children.get(t.parent_id) ?? [];
    list.push(t);
    children.set(t.parent_id, list);
  }
  const out: Issue[] = [];
  const stack = [...(children.get(containerId) ?? [])];
  const seen = new Set<string>();
  while (stack.length) {
    const t = stack.pop()!;
    if (seen.has(t.id)) continue;
    seen.add(t.id);
    for (const child of children.get(t.id) ?? []) stack.push(child);
    if (!isContainerKind(t.kind)) out.push(t);
  }
  return out;
}

function ancestors(issue: Issue, byId: Readonly<Record<string, Issue>>): Issue[] {
  const chain: Issue[] = [];
  const seen = new Set<string>([issue.id]);
  let parent = issue.parent_id ? byId[issue.parent_id] : undefined;
  while (parent && !seen.has(parent.id)) {
    seen.add(parent.id);
    chain.push(parent);
    parent = parent.parent_id ? byId[parent.parent_id] : undefined;
  }
  return chain;
}

function laneOf(issue: Issue, byId: Readonly<Record<string, Issue>>, projects: readonly Project[], laneBy: SwimlaneBy): { key: string; name: string; rollupId?: string } {
  if (laneBy === 'project') {
    const p = projects.find((x) => x.id === issue.project_id);
    return { key: `p:${issue.project_id}`, name: p?.name || 'Project' };
  }
  const chain = ancestors(issue, byId);
  if (laneBy === 'epic') {
    const epic = chain.find((x) => x.kind === 'epic');
    if (epic) return { key: `e:${epic.id}`, name: epic.title, rollupId: epic.id };
    return { key: 'no-epic', name: 'No epic' };
  }
  const initiative = chain.find((x) => x.kind === 'initiative');
  if (initiative) return { key: `i:${initiative.id}`, name: initiative.title, rollupId: initiative.id };
  return { key: 'no-initiative', name: 'No initiative' };
}

function emptyCells(): Record<BoardColumn, BoardCard[]> {
  return { backlog: [], queued: [], running: [], awaiting_decision: [], review: [], done: [] };
}

function visible(column: BoardColumn, status: IssueStatus | undefined, showBacklog: boolean, showClosed: boolean): boolean {
  if (column === 'backlog') return showBacklog;
  if (!showClosed && (status === 'failed' || status === 'canceled')) return false;
  return true;
}

function digestFor(issueId: string, digests: Readonly<Record<string, IssueDigestLine>>, tasks: readonly Task[]): IssueDigestLine | undefined {
  const known = digests[issueId];
  if (known) return known;
  let best: Task | undefined;
  for (const t of tasks) {
    if (t.issue_id !== issueId || !t.digest_json) continue;
    const stamp = t.completed_at || t.created_at;
    const bestStamp = best ? best.completed_at || best.created_at : '';
    if (!best || stamp > bestStamp) best = t;
  }
  return best?.digest_json ? (digestLineFromJSON(issueId, best.digest_json) ?? undefined) : undefined;
}

const SESSION_LIVE = new Set(['assigned', 'running', 'idle', 'waiting_input']);

/**
 * Whether an issue the user works on directly waits for them: it has sessions they
 * started on it that are open (direct, not ended), and every one waits for the user.
 */
function waitsForUser(issueId: string, tasks: readonly Task[], activity: BoardInputs['taskActivity']): boolean {
  let open = 0;
  for (const t of tasks) {
    if (t.issue_id !== issueId || t.origin !== 'direct' || !SESSION_LIVE.has(t.status)) continue;
    if (!sessionWaitsForUser(t, activity?.(t.id))) return false;
    open++;
  }
  return open > 0;
}

interface Placed {
  card: BoardCard;
  issue?: Issue;
  rollupId?: string;
  expedite: boolean;
}

/** Columns, swimlanes and per-lane rollups for the Work board. */
export function buildIssueBoard(inp: BoardInputs): IssueBoard {
  const byId: Record<string, Issue> = {};
  for (const t of inp.issues) byId[t.id] = t;
  const issueIds = new Set(inp.issues.map((t) => t.id));

  const placed: Placed[] = [];
  for (const t of inp.issues) {
    if (isContainerKind(t.kind)) continue;
    const column = columnForStatus(t.status);
    const lane = laneOf(t, byId, inp.projects, inp.laneBy);
    const blockers = unfinishedBlockers(t.id, inp.edges, byId);
    const digest = digestFor(t.id, inp.digests, inp.tasks);
    const worker = t.lease?.worker_id ? inp.workers[t.lease.worker_id] : undefined;
    const leased = t.lease?.task_id ? inp.tasks.find((task) => task.id === t.lease?.task_id) : undefined;
    const machine = worker?.name || digest?.machine || '';
    const agent = leased?.agent || digest?.agent || '';
    const acceptance = t.acceptance ?? [];
    const stall = column !== 'review' && column !== 'done' ? inp.issueStall?.(t) : undefined;
    const stallLine = sessionStallLine(stall, inp.now ?? Date.now());
    placed.push({
      issue: t,
      rollupId: lane.rollupId,
      expedite: t.priority === 'P0' && column !== 'done',
      card: {
        id: t.id,
        sid: t.sid,
        label: issueLabel(t),
        labelNote: issueInternalNote(t),
        kind: 'issue',
        title: t.title,
        column,
        priority: t.priority,
        blocked: column === 'queued' && blockers.length > 0,
        waiting: column === 'running' && !t.lease && waitsForUser(t.id, inp.tasks, inp.taskActivity),
        stall: stallLine,
        stallTitle: stallLine ? stall?.facts || stallLine : undefined,
        blockers,
        acceptanceDone: acceptance.filter((a) => a.done).length,
        acceptanceTotal: acceptance.length,
        attempt: t.attempt ?? 0,
        leaseMachine: column === 'running' ? machine : '',
        leaseAgent: column === 'running' ? agent : '',
        digest: digest?.summary || '',
        projectName: inp.projects.find((p) => p.id === t.project_id)?.name || '',
        laneKey: lane.key,
        laneName: lane.name,
        agent,
        machine,
        now: digest?.summary || '',
      },
    });
  }

  for (const it of inp.adHoc) {
    if (!it.column) continue;
    if (it.task?.issue_id && issueIds.has(it.task.issue_id)) continue;
    const lane =
      inp.laneBy === 'project'
        ? { key: it.projectKey, name: it.projectName }
        : { key: 'ad-hoc', name: 'Ad-hoc' };
    placed.push({
      expedite: inp.expedited(it.id) && it.column !== 'done',
      card: {
        id: it.id,
        sid: it.sid,
        label: displayId(it.sid),
        kind: it.kind,
        title: it.title,
        column: it.column,
        blocked: false,
        waiting: false,
        blockers: [],
        acceptanceDone: 0,
        acceptanceTotal: 0,
        attempt: 0,
        leaseMachine: '',
        leaseAgent: '',
        digest: '',
        projectName: it.projectName,
        laneKey: lane.key,
        laneName: lane.name,
        agent: it.sessionKind === 'terminal' ? 'terminal' : it.agent,
        machine: it.machine,
        now: it.now,
        control: it.control,
        work: it,
      },
    });
  }

  const columns = BOARD_COLUMNS.filter((c) => c !== 'backlog' || inp.showBacklog);
  const rollups = new Map<string, IssueRollup>();
  const byLane = new Map<string, { name: string; rollupId?: string; issues: Issue[] }>();
  for (const p of placed) {
    if (!p.issue) continue;
    let bucket = byLane.get(p.card.laneKey);
    if (!bucket) {
      bucket = { name: p.card.laneName, rollupId: p.rollupId, issues: [] };
      byLane.set(p.card.laneKey, bucket);
    }
    bucket.issues.push(p.issue);
  }
  for (const [key, bucket] of byLane) {
    const items = bucket.rollupId ? descendantWorkIssues(bucket.rollupId, inp.issues) : bucket.issues;
    const roll = rollupOf(items, inp.edges, byId, bucket.rollupId ?? '');
    if (roll.total > 0) rollups.set(key, roll);
  }

  const expedite = emptyCells();
  const lanes = new Map<string, BoardLane>();
  const pri: Record<string, number> = { P0: 0, P1: 1, P2: 2, P3: 3 };
  const sorted = [...placed].sort((a, b) => (pri[a.card.priority || 'P2'] ?? 2) - (pri[b.card.priority || 'P2'] ?? 2) || a.card.title.localeCompare(b.card.title));
  for (const p of sorted) {
    const status = p.issue?.status;
    if (!visible(p.card.column, status, inp.showBacklog, inp.showClosed)) continue;
    if (p.expedite) {
      expedite[p.card.column].push(p.card);
      continue;
    }
    let lane = lanes.get(p.card.laneKey);
    if (!lane) {
      lane = { key: p.card.laneKey, name: p.card.laneName, expedite: false, rollup: rollups.get(p.card.laneKey), cells: emptyCells() };
      lanes.set(p.card.laneKey, lane);
    }
    lane.cells[p.card.column].push(p.card);
  }

  const expIssues = placed.filter((p) => p.expedite && p.issue).map((p) => p.issue!);
  const expRoll = rollupOf(expIssues, inp.edges, byId);
  const expLane: BoardLane = {
    key: 'expedite',
    name: 'Expedite',
    expedite: true,
    rollup: expRoll.total > 0 ? expRoll : undefined,
    cells: expedite,
  };
  const rest = [...lanes.values()].sort((a, b) => a.name.localeCompare(b.name));
  return { columns, lanes: [expLane, ...rest] };
}
