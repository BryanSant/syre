import { DEFAULT_WORK_NAME, SessionStall, ShownActivity, WaitCondition } from '../models/activity.models';
import { Hold } from '../models/control.models';
import { ChatSession, DEFAULT_PROJECT_ID, GitSummary, Project, Repo, Task, Worker, unambiguousRepoProjectId } from '../models/syre.models';
import { QuestionView, isPending } from '../models/question.models';
import { NEW_SESSION_TITLE, chatTitle, isPlaceholderTitle, isUntitledTask, projectForPath } from './activity-logic';

/**
 * The mode UI's one view of "a piece of work": a task (agent CLI or shell in a PTY) or an
 * agent chat, with where it runs, what it is for and what state it is in. Pure functions
 * here; WorkStore wires them to the stores. The activity/load/narration work replaces the
 * `now` and grouping inputs later without touching the views.
 */

/** Board column (Work mode); null = not on the board (old, idle). */
export type WorkColumn = 'queued' | 'running' | 'awaiting_decision' | 'review' | 'done';

/** The control annunciator (ui-paradigms §4.9) plus lifecycle labels for finished work. */
export type ControlLabel = 'AUTO' | 'ORCH' | 'ASKING' | 'HELD' | 'SUSPENDED' | 'YOU' | 'STALE' | 'QUEUED' | 'IDLE' | 'DONE' | 'FAILED' | 'STOPPED';

export type WorkSessionKind = 'chat' | 'terminal' | 'agent';

export interface WorkItem {
  id: string;
  sid: string;
  kind: 'task' | 'chat';
  /** chat: agent chat transcript; agent: agent CLI in a PTY; terminal: a shell. */
  sessionKind: WorkSessionKind;
  title: string;
  /** True when the session has no real title yet (renders as italic "New session"). */
  untitled?: boolean;
  agent: string;
  workerId: string;
  machine: string;
  projectKey: string;
  projectName: string;
  status: string;
  column: WorkColumn | null;
  control: ControlLabel;
  /** Running, queued, waiting on the user, held or suspended. */
  live: boolean;
  /** Actively occupies a machine concurrency slot (not queued, observed, suspended, or idle/done with open questions). */
  occupiesSlot: boolean;
  /** The machine it runs on stopped reporting while the work was live. */
  stale: boolean;
  /** Started outside Syre (the user's own agent session, seen on the machine): read-only. */
  observed: boolean;
  /** The app an observed session was started in ("VS Code"), when its agent records it. */
  observedClient?: string;
  /** Owning parent task ID when this observed session was spawned inside another session's process tree. */
  parentTaskId?: string;
  origin: string;
  goal: string;
  now: string;
  /** The full tool line behind a summarised now (hover title). */
  nowTitle?: string;
  questions: number;
  hold?: Hold;
  /** Finished with commits or a diff: something to review. */
  hasChanges: boolean;
  createdAt: string;
  updatedAt: string;
  finishedAt?: string;
  task?: Task;
  chat?: ChatSession;
}

export interface WorkInputs {
  tasks: readonly Task[];
  chats: readonly ChatSession[];
  workers: Record<string, Worker>;
  projects: readonly Project[];
  repos: readonly Repo[];
  questions: readonly QuestionView[];
  holds: readonly Hold[];
  /** Task ids the user has control of (Take Control). */
  interactive: (taskId: string) => boolean;
  /** Review decisions: id -> approved/rejected. */
  reviewed: Record<string, string>;
  /** Chat status as the transcript knows it (fresher than the session row). */
  chatStatus?: (chatId: string) => string | undefined;
  /** What a chat is doing right now (the running tool), if known. */
  chatNow?: (chatId: string) => string;
  /** Whether a session ("task:<id>" or "chat:<id>") has running background sub-agents. */
  hasActiveAgents?: (key: string) => boolean;
  now?: number;
}

const TASK_TERMINAL = new Set(['completed', 'failed', 'canceled']);
const TASK_LIVE = new Set(['queued', 'assigned', 'running', 'idle', 'waiting_input', 'suspended']);
const CHAT_LIVE = new Set(['starting', 'working', 'awaiting_decision', 'suspended']);
const CHAT_SLOT = new Set(['starting', 'working', 'awaiting_decision']);
const OBSERVED_LIVE = new Set(['running', 'waiting_input', 'suspended']);

/**
 * The app an observed session was started in, for "started in …" (undefined when
 * unknown). Copilot records it as client_name: VS Code's Copilot Chat agent mode runs
 * through the Copilot CLI agent host.
 */
export function observedClientLabel(client: string | undefined): string | undefined {
  const c = (client ?? '').trim();
  if (!c) return undefined;
  const lower = c.toLowerCase();
  if (lower.startsWith('vscode')) return 'VS Code';
  if (lower === 'github/cli') return 'Copilot CLI';
  if (lower === 'github/acp') return 'an ACP client';
  return c.length > 40 ? c.slice(0, 39) + '…' : c;
}

/**
 * Whether a task backs a chat the user started on an issue: the chat's session, open for
 * the chat's life (running during a turn, idle between turns). It holds no slot of its
 * own: its turns count through the chat, as every chat's do.
 */
export function isDirectChatSession(t: Partial<Pick<Task, 'mode' | 'origin'>>): boolean {
  return t.mode === 'chat' && t.origin === 'direct';
}

/** Whether a task is working on its machine (Syre's or an observed one; an idle observed session, a scratch task or a chat's own session is not). */
export function occupiesSlot(t: Pick<Task, 'status' | 'origin'> & Partial<Pick<Task, 'mode'>>): boolean {
  if (t.origin === 'scratch' || isDirectChatSession(t)) return false;
  if (t.origin === 'external') return t.status === 'running' || t.status === 'waiting_input';
  return t.status === 'assigned' || t.status === 'running' || t.status === 'waiting_input' || t.status === 'idle';
}

/**
 * Whether a live session sits waiting for the user rather than working: a chat between
 * turns (its task idle), an agent in a terminal at its prompt (waiting_input), or a shell
 * with no command running (its activity, when known, is not working).
 */
export function sessionWaitsForUser(t: Pick<Task, 'status' | 'agent'>, activity?: ShownActivity): boolean {
  if (t.status === 'idle' || t.status === 'waiting_input') return true;
  return t.status === 'running' && t.agent === 'shell' && activity?.state !== 'working';
}

/** A duration as the hub writes it in stall facts: "45s", "12m", "1h05m". */
export function stallDuration(ms: number): string {
  const sec = Math.max(0, Math.floor(ms / 1000));
  if (sec < 60) return `${sec}s`;
  const m = Math.floor(sec / 60);
  if (m < 60) return `${m}m`;
  return `${Math.floor(m / 60)}h${String(m % 60).padStart(2, '0')}m`;
}

/** A moment as a local wall clock "15:40". */
export function stallClock(iso: string | undefined): string {
  const t = iso ? Date.parse(iso) : NaN;
  if (Number.isNaN(t)) return '';
  const d = new Date(t);
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
}

/** A wait condition in a few words (mirrors stall.WaitCondition.Text). */
export function waitConditionText(c: WaitCondition): string {
  switch (c.kind) {
    case 'time':
      return stallClock(c.at);
    case 'job':
      return `job \`${(c.job ?? '').trim()}\` to exit`;
    case 'issue':
      return c.status ? `issue ${c.issue} to reach ${c.status}` : `issue ${c.issue} to finish`;
    case 'ci_checks':
      return `CI checks of PR ${c.pr}`;
  }
  return c.kind;
}

/**
 * The one line the Plan board card and the Work view show for a session's stall record
 * (docs/design/stall-handling.md), or undefined when there is nothing to say (active,
 * waiting for the user, paused). The hub broadcasts state changes only: the quiet time
 * runs on here from quiet_since.
 */
export function sessionStallLine(stall: SessionStall | undefined, nowMs = Date.now()): string | undefined {
  if (!stall) return undefined;
  switch (stall.state) {
    case 'declared': {
      const w = stall.wait;
      if (!w) return undefined;
      let label = (w.what ?? '').trim();
      if (w.condition && w.condition.kind !== 'time') label = waitConditionText(w.condition);
      else if (!label && w.condition) label = `until ${waitConditionText(w.condition)}`;
      return `Waiting on ${label || 'a declared wait'} until ${stallClock(w.until)}`;
    }
    case 'interrupted': {
      const since = Date.parse(stall.quiet_since ?? '');
      const at = Date.parse(stall.interrupted_at ?? '');
      const after = !Number.isNaN(since) && !Number.isNaN(at) ? ` after ${stallDuration(at - since)}` : '';
      return `Interrupted${after} of no activity`;
    }
    case 'stalled':
      return 'Stalled: attempt ended';
    case 'quiet': {
      const since = Date.parse(stall.quiet_since ?? '');
      const quietMs = Number.isNaN(since) ? 0 : nowMs - since;
      const head = `Quiet ${stallDuration(quietMs)}`;
      if (stall.shape === 'mid_turn' && (!stall.subject || stall.subject === 'the agent')) return `${head}: the agent is silent`;
      const subject = stall.subject || 'its jobs';
      const plural = /^\d+ background jobs$/.test(subject);
      const what = stall.command_state === 'polling' ? 'I/O only' : 'no CPU or output';
      return `${head}: ${subject} ${plural ? 'show' : 'shows'} ${what}`;
    }
  }
  return undefined;
}

/** Whether a chat's status actively occupies a machine concurrency slot (not idle/done/failed/cancelled/suspended, even with open questions). */
export function chatOccupiesSlot(status: string): boolean {
  return CHAT_SLOT.has(status);
}

/** Whether a chat's origin indicates it is managed by Syre (Orchestrator, autopilot, or cross-review). */
export function isManagedChatOrigin(origin: string | undefined): boolean {
  return origin === 'orchestrator' || origin === 'autopilot' || origin === 'review';
}

/** Whether a session hold was created by the user clicking Take Control. */
export function isTakeControlHold(h: Hold | undefined): boolean {
  return !!h && h.scope_kind === 'session' && (h.summary ?? '').startsWith('The user took control of ');
}

/** Whether a WorkItem is an automated/managed agent chat (read-only until Take Control). */
export function isManagedChatItem(it: Pick<WorkItem, 'kind' | 'origin' | 'chat'>): boolean {
  return it.kind === 'chat' && !it.chat?.fleet_tools && isManagedChatOrigin(it.origin);
}

/** Working sessions per worker id: tasks (Syre's and observed ones) and chats, never an Orchestrator chat. */
export function countWorkerSlots(
  tasks: readonly (Pick<Task, 'id' | 'worker_id' | 'status' | 'origin'> & Partial<Pick<Task, 'mode'>>)[],
  items: readonly (Pick<WorkItem, 'kind' | 'occupiesSlot' | 'workerId' | 'chat'> & Partial<Pick<WorkItem, 'id'>>)[],
): Map<string, number> {
  const chatTaskIds = new Set<string>();
  const taskItemActive = new Map<string, boolean>();
  for (const it of items) {
    if (it.kind === 'chat' && it.chat?.task_id) chatTaskIds.add(it.chat.task_id);
    if (it.kind === 'task' && it.id) taskItemActive.set(it.id, it.occupiesSlot);
  }
  const running = new Map<string, number>();
  for (const t of tasks) {
    if (t.id && chatTaskIds.has(t.id)) continue;
    const active = (t.id ? taskItemActive.get(t.id) : undefined) ?? occupiesSlot(t);
    if (active && t.worker_id) running.set(t.worker_id, (running.get(t.worker_id) ?? 0) + 1);
  }
  for (const it of items) {
    if (it.kind === 'chat' && it.occupiesSlot && !it.chat?.fleet_tools && it.workerId) {
      running.set(it.workerId, (running.get(it.workerId) ?? 0) + 1);
    }
  }
  return running;
}

export function startOfToday(now = Date.now()): number {
  const d = new Date(now);
  d.setHours(0, 0, 0, 0);
  return d.getTime();
}

export function firstLine(text: string | undefined, max = 90): string {
  const line = (text ?? '').split('\n').map((l) => l.trim()).find((l) => l) ?? '';
  return line.length > max ? `${line.slice(0, max - 1)}…` : line;
}

export function lastLine(text: string | undefined, max = 120): string {
  const lines = (text ?? '').split('\n').map((l) => l.trim()).filter((l) => l);
  const line = lines[lines.length - 1] ?? '';
  return line.length > max ? `${line.slice(0, max - 1)}…` : line;
}

export function parseGitSummary(json: string | undefined): GitSummary | null {
  if (!json) return null;
  try {
    const g = JSON.parse(json) as GitSummary;
    return g && typeof g === 'object' ? g : null;
  } catch {
    return null;
  }
}

export function hasGitChanges(g: GitSummary | null): boolean {
  return !!g && ((g.commits?.length ?? 0) > 0 || !!g.diff_stat?.trim() || (g.dirty_files?.length ?? 0) > 0);
}

function defaultProjectRef(projects: readonly Project[]): { key: string; name: string } {
  const def = projects.find((p) => p.is_default || p.id === DEFAULT_PROJECT_ID);
  const id = def?.id || DEFAULT_PROJECT_ID;
  return { key: `p:${id}`, name: def?.name || DEFAULT_WORK_NAME };
}

function realProjectRef(projectId: string | null | undefined, projects: readonly Project[]): { key: string; name: string } | null {
  if (!projectId || projectId === DEFAULT_PROJECT_ID) return null;
  const p = projects.find((x) => x.id === projectId && !x.is_default);
  return p ? { key: `p:${p.id}`, name: p.name } : null;
}

/**
 * Resolves a task or chat to a real project lane (`p:<id>`), falling back to the built-in
 * Ad-hoc project (`p:<defaultProjectId>`). Never synthesizes directory or pseudo lanes.
 */
function resolveWorkProject(
  projectId: string | undefined,
  repoId: string | undefined,
  workerId: string | undefined,
  dir: string | undefined,
  projects: readonly Project[],
  repos: readonly Repo[],
  workers?: readonly Worker[] | Record<string, Worker>,
): { key: string; name: string } {
  const explicit = realProjectRef(projectId, projects);
  if (explicit) return explicit;
  if (repoId) {
    const r = repos.find((x) => x.id === repoId);
    const fromRepo = realProjectRef(r ? unambiguousRepoProjectId(r) : null, projects);
    if (fromRepo) return fromRepo;
  }
  const matched = realProjectRef(projectForPath(repos, workerId, dir, workers), projects);
  if (matched) return matched;
  return defaultProjectRef(projects);
}

/** The project a task belongs to: explicit project, repo's project, checkout path match, else Ad-hoc. */
export function taskProject(
  t: Task,
  projects: readonly Project[],
  repos: readonly Repo[],
  workers?: readonly Worker[] | Record<string, Worker>,
): { key: string; name: string } {
  return resolveWorkProject(t.project_id, t.repo_id, t.worker_id, t.effective_dir || t.workdir, projects, repos, workers);
}

/** The project a chat belongs to: explicit project, checkout path match, else Ad-hoc. */
export function chatProject(
  c: ChatSession,
  projects: readonly Project[] = [],
  repos: readonly Repo[] = [],
  workers?: readonly Worker[] | Record<string, Worker>,
): { key: string; name: string } {
  return resolveWorkProject(c.project_id, undefined, c.worker_id, c.cwd, projects, repos, workers);
}

function isShell(t: Task): boolean {
  return t.agent === 'shell' || t.session_kind === 'terminal';
}

function taskNow(t: Task, w: Worker | undefined): string {
  switch (t.status) {
    case 'queued':
      return 'Queued: waiting for a free slot';
    case 'assigned':
      return `Starting on ${w?.name ?? 'its machine'}`;
    case 'waiting_input':
      return 'Waiting for your input';
    case 'idle':
      return 'Open, waiting for you';
    case 'suspended':
      return t.suspended_by === 'pause' ? 'Paused by Pause everything' : 'Suspended: processes frozen';
    case 'completed':
      return lastLine(t.summary) || 'Finished';
    case 'failed':
      return lastLine(t.summary) || `Failed${t.exit_code != null ? ` (exit ${t.exit_code})` : ''}`;
    case 'canceled':
      return 'Canceled';
  }
  return lastLine(t.summary) || (isShell(t) ? 'Shell open' : 'Working');
}

function chatNowText(status: string, running: string): string {
  switch (status) {
    case 'starting':
      return 'Starting';
    case 'ready':
      return 'Ready';
    case 'working':
      return running || 'Working';
    case 'awaiting_decision':
      return 'Waiting for your answer';
    case 'suspended':
      return 'Suspended: processes frozen';
    case 'dormant':
      return 'Dormant';
    case 'failed':
      return 'The last turn failed';
    case 'canceled':
      return 'The last turn was stopped';
  }
  return 'Waiting for your next message';
}

/** Every piece of work the mode UI shows, newest first. */
export function buildWorkItems(inp: WorkInputs): WorkItem[] {
  const now = inp.now ?? Date.now();
  const today = startOfToday(now);
  const qByTask = new Map<string, number>();
  const qByChat = new Map<string, number>();
  for (const q of inp.questions) {
    if (!isPending(q)) continue;
    if (q.task_id) qByTask.set(q.task_id, (qByTask.get(q.task_id) ?? 0) + 1);
    else if (q.chat_id) qByChat.set(q.chat_id, (qByChat.get(q.chat_id) ?? 0) + 1);
  }
  const holdFor = (taskId: string, chatId: string) =>
    inp.holds.find((h) => h.scope_kind === 'session' && ((taskId && h.task_id === taskId) || (chatId && h.chat_id === chatId)));

  const tasksById = new Map<string, Task>();
  for (const t of inp.tasks) tasksById.set(t.id, t);
  const chatBackedTaskIds = new Set<string>();
  for (const c of inp.chats) {
    if (c.backend === 'agent' && c.task_id) {
      chatBackedTaskIds.add(c.task_id);
    }
  }

  const out: WorkItem[] = [];
  for (const t of inp.tasks) {
    if (t.origin === 'scratch') continue;
    if (chatBackedTaskIds.has(t.id)) continue;
    const w = inp.workers[t.worker_id];
    const questions = qByTask.get(t.id) ?? 0;
    const hold = holdFor(t.id, '');
    const finished = TASK_TERMINAL.has(t.status);
    const observed = t.origin === 'external';
    const hasSubagents = !finished && !!inp.hasActiveAgents?.(`task:${t.id}`);
    // An observed session idle at its prompt, with no sub-agents running, is not work in flight.
    const live = observed ? OBSERVED_LIVE.has(t.status) || hasSubagents : TASK_LIVE.has(t.status) || hasSubagents;
    const stale = live && t.status !== 'queued' && !!w && w.status !== 'online';
    const git = parseGitSummary(t.git_summary_json);
    const hasChanges = t.status === 'completed' && hasGitChanges(git);
    const finishedAt = t.completed_at || undefined;
    const reviewed = inp.reviewed[t.id];
    let column: WorkColumn | null = null;
    if (t.status === 'queued' || t.status === 'assigned') column = 'queued';
    else if (t.status === 'waiting_input' || (live && questions > 0)) column = 'awaiting_decision';
    else if (live) column = 'running';
    else if (observed) column = null;
    else if (hasChanges && !reviewed) column = 'review';
    else if (finished && Date.parse(finishedAt || t.created_at) >= today) column = 'done';
    let control: ControlLabel;
    if (finished) control = t.status === 'failed' ? 'FAILED' : t.status === 'canceled' ? 'STOPPED' : 'DONE';
    else if (inp.interactive(t.id)) control = 'YOU';
    else if (stale) control = 'STALE';
    else if (t.status === 'suspended') control = 'SUSPENDED';
    else if (hold) control = 'HELD';
    else if (t.status === 'waiting_input' || questions > 0) control = 'ASKING';
    else if (t.status === 'queued') control = 'QUEUED';
    else if (t.origin === 'orchestrator' || t.parent_chat_id) control = 'ORCH';
    else control = 'AUTO';
    const proj = taskProject(t, inp.projects, inp.repos, inp.workers);
    const shell = isShell(t);
    const untitled = isUntitledTask(t);
    const cleanTitle = isPlaceholderTitle(t.title) ? '' : firstLine(t.title, 60);
    const title =
      cleanTitle ||
      firstLine(t.prompt, 60) ||
      firstLine(t.issue_title, 60) ||
      (shell ? `${w?.name ?? 'shell'} terminal` : NEW_SESSION_TITLE);
    const goal =
      firstLine(t.prompt) ||
      (shell ? 'Terminal' : cleanTitle || firstLine(t.issue_title) || NEW_SESSION_TITLE);
    out.push({
      id: t.id,
      sid: t.sid,
      kind: 'task',
      sessionKind: shell ? 'terminal' : 'agent',
      title,
      untitled,
      agent: t.agent,
      workerId: t.worker_id,
      machine: w?.name ?? '',
      projectKey: proj.key,
      projectName: proj.name,
      status: t.status,
      column,
      control,
      live,
      occupiesSlot: occupiesSlot(t) || hasSubagents,
      stale,
      observed,
      observedClient: observed ? observedClientLabel(t.client) : undefined,
      parentTaskId: t.parent_task_id || undefined,
      origin: t.origin || 'orchestrator',
      goal,
      now: taskNow(t, w),
      questions,
      hold,
      hasChanges,
      createdAt: t.created_at,
      updatedAt: t.completed_at || t.started_at || t.created_at,
      finishedAt,
      task: t,
    });
  }

  for (const c of inp.chats) {
    if (c.backend !== 'agent') continue;
    const linkedTask = c.task_id ? tasksById.get(c.task_id) : undefined;
    const status = inp.chatStatus?.(c.id) || c.status || 'idle';
    const w = c.worker_id ? inp.workers[c.worker_id] : undefined;
    const questions = (qByChat.get(c.id) ?? 0) + (linkedTask ? (qByTask.get(linkedTask.id) ?? 0) : 0);
    const hold = holdFor(linkedTask?.id ?? '', c.id);
    const hasSubagents = status !== 'dormant' && status !== 'released' && !!inp.hasActiveAgents?.(`chat:${c.id}`);
    const live = CHAT_LIVE.has(status) || questions > 0 || hasSubagents;
    const stale = live && !!w && w.status !== 'online';
    const updated = c.updated_at || c.created_at;
    const origin = c.origin || (c.fleet_tools ? 'orchestrator' : 'direct');
    const managed = !c.fleet_tools && isManagedChatOrigin(origin);
    const hasUserControl = inp.interactive(c.id) || isTakeControlHold(hold);
    const git = linkedTask ? parseGitSummary(linkedTask.git_summary_json) : null;
    const hasChanges = !live && !!linkedTask && hasGitChanges(git);
    const reviewed = linkedTask ? inp.reviewed[linkedTask.id] : undefined;
    let column: WorkColumn | null = null;
    if (status === 'awaiting_decision' || questions > 0) column = 'awaiting_decision';
    else if (CHAT_LIVE.has(status)) column = 'running';
    else if (hasChanges && !reviewed) column = 'review';
    else if (Date.parse(updated) >= today) column = 'done';
    let control: ControlLabel;
    if (stale) control = 'STALE';
    else if (status === 'suspended') control = 'SUSPENDED';
    else if (managed && hasUserControl) control = 'YOU';
    else if (hold) control = 'HELD';
    else if (status === 'awaiting_decision' || questions > 0) control = 'ASKING';
    else if (status === 'failed') control = 'FAILED';
    else if (status === 'ready') control = 'IDLE';
    else if (status === 'dormant' || status === 'released') control = 'DONE';
    else if (!live) control = w?.metrics?.open_chats?.includes(c.id) ? 'IDLE' : 'DONE';
    else if (origin === 'orchestrator' && !c.fleet_tools) control = 'ORCH';
    else control = 'AUTO';
    const proj = chatProject(c, inp.projects, inp.repos, inp.workers);
    const title = chatTitle(c);
    out.push({
      id: c.id,
      sid: c.sid,
      kind: 'chat',
      sessionKind: 'chat',
      title: title.text,
      untitled: title.untitled,
      agent: c.agent || 'agent',
      workerId: c.worker_id || '',
      machine: w?.name ?? '',
      projectKey: proj.key,
      projectName: proj.name,
      status,
      column,
      control,
      live,
      occupiesSlot: !c.fleet_tools && (chatOccupiesSlot(status) || hasSubagents),
      stale,
      observed: false,
      origin,
      goal: (linkedTask ? firstLine(linkedTask.prompt) : '') || c.title || 'Chat',
      now: chatNowText(status, inp.chatNow?.(c.id) ?? ''),
      questions,
      hold,
      hasChanges,
      createdAt: c.created_at,
      updatedAt: updated,
      finishedAt: live ? undefined : updated,
      task: linkedTask,
      chat: c,
    });
  }
  return out.sort((a, b) => (b.updatedAt || '').localeCompare(a.updatedAt || ''));
}

export interface ProjectGroup {
  key: string;
  name: string;
  items: WorkItem[];
  running: number;
  queued: number;
  asking: number;
}

const LIVE_ORDER: Record<ControlLabel, number> = {
  ASKING: 0,
  STALE: 1,
  HELD: 2,
  SUSPENDED: 3,
  YOU: 4,
  ORCH: 5,
  AUTO: 6,
  QUEUED: 7,
  IDLE: 8,
  FAILED: 9,
  STOPPED: 10,
  DONE: 11,
};

/** Queue work grouped by project (busiest first); inside a group by attention, then age. */
export function groupByProject(items: readonly WorkItem[]): ProjectGroup[] {
  const map = new Map<string, ProjectGroup>();
  for (const it of items) {
    let g = map.get(it.projectKey);
    if (!g) {
      g = { key: it.projectKey, name: it.projectName, items: [], running: 0, queued: 0, asking: 0 };
      map.set(it.projectKey, g);
    }
    g.items.push(it);
    if (it.column === 'queued') g.queued++;
    else if (it.control === 'ASKING') g.asking++;
    else g.running++;
  }
  for (const g of map.values()) {
    g.items.sort((a, b) => LIVE_ORDER[a.control] - LIVE_ORDER[b.control] || (a.createdAt || '').localeCompare(b.createdAt || ''));
  }
  return [...map.values()].sort((a, b) => b.items.length - a.items.length || a.name.localeCompare(b.name));
}

/** A machine's admission state in words ("pacing", "holding", "throttled"); "" while it accepts work. */
export function admissionWord(w: Pick<Worker, 'admission'>): string {
  switch (w.admission?.state) {
    case 'pacing':
      return 'pacing';
    case 'holding':
      return 'holding';
    case 'cooling_down':
      return 'cooling down';
    case 'full':
      return 'throttled';
    case 'paused':
      return 'paused';
    default:
      return '';
  }
}

/** The kind of machine policy rule that refuses new work, in words ("quiet hours", "busy"). */
export function policyRefusalWord(rule: string): string {
  switch (rule) {
    case 'role':
      return 'control only';
    case 'quiet_hours':
      return 'quiet hours';
    case 'min_free_ram':
      return 'RAM floor';
    case 'max_sessions':
      return 'at max sessions';
    case 'max_loadavg':
    case 'reserve_cpu':
      return 'busy';
    default:
      return 'policy';
  }
}

export interface MachineLoadLabel {
  /** The machine's name and its note. */
  text: string;
  /** What follows the name ("2 active", "pacing", "offline 4m"); "" for an idle machine. */
  note: string;
  tone: 'muted' | 'warn' | 'stale';
  /** Why the machine isn't admitting work, for a tooltip. */
  reason?: string;
}

/**
 * "desk", "desk · 3 active", "mac · 4 active, holding", "wsl · draining", "gpu-box offline 4m"
 * for the phone's fleet list. Never shows slot fractions.
 */
export function machineLoadLabel(w: Worker, running: number, now = Date.now()): MachineLoadLabel {
  if (w.status !== 'online') {
    const since = w.last_seen_at ? Math.max(0, Math.round((now - Date.parse(w.last_seen_at)) / 60000)) : 0;
    const ago = since >= 60 * 24 ? `${Math.floor(since / 1440)}d` : since >= 60 ? `${Math.floor(since / 60)}h` : `${since}m`;
    const note = `offline${since ? ` ${ago}` : ''}`;
    return { text: `${w.name} ${note}`, note, tone: 'stale' };
  }
  const state = w.drained ? 'draining' : admissionWord(w);
  const note = [running ? `${running} active` : '', state].filter(Boolean).join(', ');
  const tone = state && state !== 'draining' && state !== 'paused' ? 'warn' : 'muted';
  const reason = !w.drained && state ? w.admission?.reason : undefined;
  return { text: note ? `${w.name} · ${note}` : w.name, note, tone, ...(reason ? { reason } : {}) };
}

/**
 * Whether a person can rename the session: a chat Syre runs, other than the Orchestrator's
 * own. A task is titled by its issue and an observed session by its agent. The tab's menu
 * and the Work Pipeline row's menu both ask here.
 */
export function canRenameSession(it: Pick<WorkItem, 'kind' | 'observed' | 'chat'> | undefined): boolean {
  return !!it && it.kind === 'chat' && !it.observed && !it.chat?.fleet_tools;
}
