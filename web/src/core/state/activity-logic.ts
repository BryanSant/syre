import { displayId } from '../models/issue-label';
import {
  ACTIVITY_READY_LABEL,
  ActivityState,
  DEFAULT_WORK_KEY,
  DEFAULT_WORK_NAME,
  LOAD_HEAVY_AT,
  LOAD_MEDIUM_AT,
  LoadLevel,
  NarrationSource,
  OTHER_WORK_KEY,
  OTHER_WORK_NAME,
  ProjectGroup,
  SessionActivity,
  ShownActivity,
  WorkBucket,
  WorkCounts,
  WorkItem,
} from '../models/activity.models';
import { ChatSession, Project, Repo, Task, Worker, repoNonDefaultProjectIds, unambiguousRepoProjectId } from '../models/syre.models';

/** Pure queue logic (activity fallbacks, buckets, narration, grouping); see work.store.ts. */

const TERMINAL_TASK = new Set(['completed', 'failed', 'canceled']);

export function activityKey(a: Pick<SessionActivity, 'chat_id' | 'task_id'>): string {
  return a.chat_id ? `chat:${a.chat_id}` : `task:${a.task_id ?? ''}`;
}

/** Newer wins: true when `next` should replace `prev`. */
export function isNewerActivity(prev: SessionActivity | undefined, next: SessionActivity): boolean {
  if (!prev) return true;
  return Date.parse(next.at || '') >= Date.parse(prev.at || '');
}

/** A coarse activity from a task's status, for tasks with no reported activity. */
export function activityFromTaskStatus(t: Task): ShownActivity {
  let state: ActivityState;
  let label: string | undefined;
  switch (t.status) {
    case 'queued':
      state = 'queued';
      label = 'Waiting for a machine';
      break;
    case 'assigned':
      state = 'queued';
      label = 'Starting';
      break;
    case 'running':
      state = 'thinking';
      break;
    case 'waiting_input':
      state = 'asking';
      label = 'Waiting for input';
      break;
    case 'suspended':
      state = 'blocked';
      label = t.suspended_by === 'pause' ? 'Paused (Pause everything)' : 'Suspended';
      break;
    case 'failed':
      state = 'error';
      label = firstLine(t.summary) || 'Failed';
      break;
    case 'canceled':
      state = 'done';
      label = 'Cancelled';
      break;
    default: // completed, idle
      state = 'done';
  }
  const at = t.completed_at || t.started_at || t.created_at || '';
  return { task_id: t.id, worker_id: t.worker_id, state, label, coarse: true, source: 'status', since: at, at };
}

/** A coarse activity from a chat's status pill, for chats with no reported activity. */
export function activityFromChatStatus(c: ChatSession): ShownActivity {
  let state: ActivityState;
  let label: string | undefined;
  switch (c.status) {
    case 'starting':
      state = 'queued';
      label = 'Starting the agent';
      break;
    case 'working':
      state = 'thinking';
      break;
    case 'awaiting_decision':
      state = 'asking';
      label = 'Waiting for you';
      break;
    case 'suspended':
      state = 'blocked';
      label = 'Suspended';
      break;
    case 'failed':
      state = 'error';
      label = 'Failed';
      break;
    case 'cancelled':
      state = 'done';
      label = 'Cancelled';
      break;
    case 'ready':
      state = 'done';
      label = ACTIVITY_READY_LABEL;
      break;
    case 'dormant':
      state = 'done';
      break;
    default: // idle, done, ''
      state = 'done';
  }
  const at = c.updated_at || c.created_at || '';
  return { chat_id: c.id, worker_id: c.worker_id, state, label, coarse: true, source: 'status', since: at, at };
}

/** The bucket a session counts in. A terminal task status wins over a stale activity. */
export function bucketOf(a: ShownActivity, taskStatus?: string): WorkBucket {
  if (taskStatus && TERMINAL_TASK.has(taskStatus)) return 'done';
  switch (a.state) {
    case 'asking':
      return 'awaiting_decision';
    case 'blocked':
      return 'blocked';
    case 'queued':
      return 'queued';
    case 'done':
    case 'error':
      return 'done';
    default:
      return 'running';
  }
}

export function emptyCounts(): WorkCounts {
  return { running: 0, queued: 0, awaiting_decision: 0, blocked: 0, done: 0, failed: 0 };
}

export function loadLevelOf(score: number): LoadLevel {
  if (score > LOAD_HEAVY_AT) return 'heavy';
  if (score >= LOAD_MEDIUM_AT) return 'medium';
  return 'light';
}

export function firstLine(s: string | undefined | null, max = 120): string {
  const line = (s ?? '')
    .split('\n')
    .map((l) => l.trim())
    .find((l) => l.length > 0);
  if (!line) return '';
  const one = line.replace(/\s+/g, ' ');
  return one.length > max ? one.slice(0, max - 1) + '…' : one;
}

/**
 * Extracts the final prose paragraph from an agent reply (skipping trailing fenced code
 * blocks and horizontal rules when preceding prose exists), lightly stripped of Markdown.
 * Used as a fallback for Task.summary when SessionActivity.settlement isn't populated.
 */
export function extractLastParagraph(text: string | undefined | null, max = 600): string {
  const normalized = (text ?? '').replace(/\r\n?/g, '\n').trim();
  if (!normalized) return '';
  const blocks: Array<{ lines: string[]; code: boolean }> = [];
  let cur: string[] = [];
  let inFence = false;
  let fenceChar = '';
  const flush = (code: boolean) => {
    if (cur.length) {
      blocks.push({ lines: cur, code });
      cur = [];
    }
  };
  for (const line of normalized.split('\n')) {
    const trimmed = line.trim();
    if (!inFence) {
      if (trimmed.startsWith('```') || trimmed.startsWith('~~~')) {
        flush(false);
        inFence = true;
        fenceChar = trimmed[0];
        cur.push(line);
        continue;
      }
      if (!trimmed) {
        flush(false);
        continue;
      }
      cur.push(line);
    } else {
      cur.push(line);
      if (trimmed.length >= 3 && trimmed[0] === fenceChar && [...trimmed].every((c) => c === fenceChar)) {
        flush(true);
        inFence = false;
        fenceChar = '';
      }
    }
  }
  flush(inFence);

  const isHR = (l: string) => /^([-*_]\s*){3,}$/.test(l.trim());
  let chosen: { lines: string[]; code: boolean } | undefined;
  let fallbackCode: { lines: string[]; code: boolean } | undefined;
  for (let i = blocks.length - 1; i >= 0; i--) {
    const b = blocks[i];
    if (b.code) {
      fallbackCode ??= b;
      continue;
    }
    if (b.lines.every((l) => !l.trim() || isHR(l))) continue;
    chosen = b;
    break;
  }
  chosen ??= fallbackCode;
  if (!chosen) return '';

  let out: string;
  if (chosen.code) {
    out = chosen.lines
      .filter((l, i, arr) => {
        const t = l.trim();
        if (!t) return false;
        if ((i === 0 || i === arr.length - 1) && (t.startsWith('```') || t.startsWith('~~~'))) return false;
        return true;
      })
      .map((l) => l.trim())
      .join('\n');
  } else {
    let hasList = false;
    const cleaned: string[] = [];
    for (const raw of chosen.lines) {
      let l = raw.trim();
      if (!l || isHR(l)) continue;
      l = l.replace(/^>\s?/, '').replace(/^#{1,6}\s+/, '');
      if (/^(\s*([-*+•]|\d+[.)])\s+)/.test(l)) hasList = true;
      l = l
        .replace(/!\[([^\]]*)\]\([^)]+\)/g, '$1')
        .replace(/\[([^\]]+)\]\([^)]+\)/g, '$1')
        .replace(/\*\*([^*]+)\*\*/g, '$1')
        .replace(/~~([^~]+)~~/g, '$1')
        .replace(/`([^`]+)`/g, '$1')
        .trim();
      if (l) cleaned.push(l);
    }
    out = hasList ? cleaned.join('\n') : cleaned.join(' ').replace(/\s+/g, ' ').trim();
  }
  if (!out || out.length <= max) return out;
  let cut = max - 1;
  const minCut = Math.floor((cut * 4) / 5);
  for (let i = cut; i >= minCut; i--) {
    if (/\s/.test(out[i])) {
      cut = i;
      break;
    }
  }
  return out.slice(0, cut).replace(/[\s.,;:-]+$/, '') + '…';
}

/** What an untitled session is called (shown italic) until a prompt, agent or user names it. */
export const NEW_SESSION_TITLE = 'New session';

/**
 * The label of the n-th (1-based, oldest first) untitled session shown together with
 * others: "New session", "New session 2", ...
 */
export function newSessionLabel(n: number): string {
  return n <= 1 ? NEW_SESSION_TITLE : `${NEW_SESSION_TITLE} ${n}`;
}

/** True for placeholder titles ("New session", "New chat", "Untitled", or blank). */
export function isPlaceholderTitle(title: string | undefined | null): boolean {
  const clean = (title ?? '').trim().toLowerCase();
  return clean === '' || clean === 'new chat' || clean === 'new session' || clean === 'untitled';
}

/** True when a non-shell task has no real title, issue title, or prompt yet. */
export function isUntitledTask(t: Pick<Task, 'title' | 'prompt' | 'issue_title' | 'agent' | 'session_kind'>): boolean {
  if (t.agent === 'shell' || t.session_kind === 'terminal') return false;
  return isPlaceholderTitle(t.title) && !t.issue_title?.trim() && !firstLine(t.prompt);
}

/** True when a chat has only its default placeholder title (not yet titled by prompt, agent, issue, or user). */
export function isUntitledChat(c: Pick<ChatSession, 'title' | 'title_source' | 'issue_id'>): boolean {
  if (c.issue_id) return false;
  if (c.title_source === 'default') return true;
  return !c.title_source && isPlaceholderTitle(c.title);
}

/** A chat's display title, and whether it is the untitled "New session" (shown italic). */
export function chatTitle(c: Pick<ChatSession, 'title' | 'title_source' | 'issue_id'>): { text: string; untitled: boolean } {
  const text = isUntitledChat(c) ? '' : firstLine(c.title);
  return text ? { text, untitled: false } : { text: NEW_SESSION_TITLE, untitled: true };
}

/** A task's short name: its title, else the issue title, else the prompt's first line, else "New session". */
export function taskTitle(t: Task): { text: string; source: NarrationSource; untitled: boolean } {
  if (t.title?.trim() && !isPlaceholderTitle(t.title)) return { text: firstLine(t.title), source: 'title', untitled: false };
  if (t.issue_title?.trim()) {
    return { text: t.issue_id ? `${t.issue_id} ${firstLine(t.issue_title)}` : firstLine(t.issue_title), source: 'issue', untitled: false };
  }
  const p = firstLine(t.prompt);
  if (p) return { text: p, source: 'prompt', untitled: false };
  if (t.agent === 'shell' || t.session_kind === 'terminal') {
    return { text: displayId(t.sid) || t.agent || 'agent', source: 'agent', untitled: false };
  }
  return { text: NEW_SESSION_TITLE, source: 'agent', untitled: true };
}

/**
 * A task's one-line "now": the orchestrator's narration, else the live tool label (or
 * question / error), else its title. Never blank.
 */
export function taskNow(t: Task, a: ShownActivity): { text: string; source: NarrationSource } {
  if (t.narration?.trim()) return { text: firstLine(t.narration), source: 'orchestrator' };
  const live = liveLine(a);
  if (live) return { text: live, source: 'activity' };
  const ttl = taskTitle(t);
  return { text: ttl.text, source: ttl.source };
}

/**
 * The full tool line of a working session (the raw label, e.g. "Run: cd /x && go test
 * ./..."), for the now line's hover title; undefined otherwise.
 */
export function nowTitle(a: ShownActivity | undefined): string | undefined {
  if (!a || a.state !== 'working') return undefined;
  const label = (a.label ?? '').trim();
  return label || undefined;
}

/** A chat's one-line "now": the live line, else its title, else the agent. */
export function chatNow(c: ChatSession, a: ShownActivity): { text: string; source: NarrationSource } {
  const live = liveLine(a);
  if (live) return { text: live, source: 'activity' };
  if (!isUntitledChat(c) && c.title?.trim()) return { text: firstLine(c.title), source: 'title' };
  return { text: `${c.agent || 'agent'} chat`, source: 'agent' };
}

/**
 * The activity's own line, when it says something specific: the hub's summary of the
 * running tool ("running tests"), else its raw label; the question; the error.
 */
function liveLine(a: ShownActivity): string {
  const label = firstLine(a.label);
  switch (a.state) {
    case 'working':
      return firstLine(a.summary) || label || (a.tool ? firstLine(a.tool) : '');
    case 'asking':
    case 'error':
    case 'blocked':
      return label;
    default:
      return '';
  }
}

function isWindowsDrivePath(s: string): boolean {
  return s.length >= 3 && /^[a-zA-Z]:[\\/]/.test(s);
}

function normalizeRemotePath(p: string): string {
  let out = p.replace(/\\/g, '/').replace(/\/+/g, '/').replace(/^\/+|\/+$/g, '');
  if (out.toLowerCase().endsWith('.git') && out.length > 4) {
    out = out.slice(0, -4).replace(/\/+$/, '');
  }
  return out;
}

function normalizeLocalPath(p: string): string {
  let out = p.replace(/\\/g, '/').replace(/\/+/g, '/').replace(/\/+$/, '');
  if (out.toLowerCase().endsWith('.git') && out.length > 4) {
    out = out.slice(0, -4).replace(/\/+$/, '');
  }
  return out || '/';
}

/** Canonicalizes a git remote URL (ssh/https/.git/trailing slash/host case). */
export function normalizeRemoteUrl(raw: string | undefined): string {
  const s = (raw ?? '').trim();
  if (!s) return '';
  if (!s.includes('://') && (s.startsWith('/') || isWindowsDrivePath(s))) {
    return normalizeLocalPath(s);
  }
  if (s.includes('://')) {
    try {
      const u = new URL(s);
      const scheme = u.protocol.replace(/:$/, '').toLowerCase();
      if (scheme === 'file') {
        const p = u.host ? `/${u.host}${u.pathname}` : u.pathname;
        return normalizeLocalPath(p);
      }
      let host = u.hostname.toLowerCase();
      if (!host) return normalizeLocalPath(u.pathname);
      const defaultPorts: Record<string, string> = { https: '443', http: '80', ssh: '22', git: '9418' };
      if (u.port && defaultPorts[scheme] !== u.port) {
        host = `${host}:${u.port}`;
      }
      const path = normalizeRemotePath(u.pathname);
      return path ? `${host}/${path}` : host;
    } catch {
      return s;
    }
  }
  const colon = s.indexOf(':');
  const slash = s.indexOf('/');
  if (colon > 0 && (slash < 0 || colon < slash)) {
    let hostPart = s.slice(0, colon);
    const pathPart = s.slice(colon + 1);
    const at = hostPart.lastIndexOf('@');
    if (at >= 0) hostPart = hostPart.slice(at + 1);
    const host = hostPart.trim().toLowerCase();
    const path = normalizeRemotePath(pathPart);
    if (!host) return path;
    return path ? `${host}/${path}` : host;
  }
  return normalizeRemotePath(s);
}

function normalizeMatchPath(p: string | undefined): string {
  const s = (p ?? '').trim();
  if (!s) return '';
  let out = s.replace(/\\/g, '/').replace(/\/+/g, '/');
  if (out.length > 1) out = out.replace(/\/+$/, '');
  return out;
}

function pathContains(root: string, target: string): boolean {
  let r = normalizeMatchPath(root);
  let t = normalizeMatchPath(target);
  if (!r || !t) return false;
  if (isWindowsDrivePath(r) && isWindowsDrivePath(t)) {
    r = r.toLowerCase();
    t = t.toLowerCase();
  }
  if (t === r) return true;
  if (r === '/') return t.startsWith('/');
  return t.startsWith(r + '/');
}

/**
 * Resolves a working directory on workerId to the sole non-default project owning the
 * registered repo whose reported checkout on that machine contains path (longest path
 * prefix match). Shared repos linked to >1 non-default project return null so callers
 * do not guess arbitrarily.
 */
export function projectForPath(
  repos: readonly Repo[],
  workerId: string | undefined,
  path: string | undefined,
  workers?: readonly Worker[] | Record<string, Worker>,
): string | null {
  if (!workerId || !path?.trim() || !workers || repos.length === 0) return null;
  const worker = Array.isArray(workers) ? workers.find((w) => w.id === workerId) : (workers as Record<string, Worker>)[workerId];
  const checkouts = worker?.facts?.checkouts;
  if (!checkouts || checkouts.length === 0) return null;

  const knownRemotes = new Set<string>();
  const projectsByRemote = new Map<string, Set<string>>();
  for (const r of repos) {
    const norm = normalizeRemoteUrl(r.remote_url);
    if (!norm) continue;
    knownRemotes.add(norm);
    let set = projectsByRemote.get(norm);
    if (!set) {
      set = new Set<string>();
      projectsByRemote.set(norm, set);
    }
    for (const pid of repoNonDefaultProjectIds(r)) {
      set.add(pid);
    }
  }

  let bestRemote: string | null = null;
  let bestLen = -1;
  for (const co of checkouts) {
    if (!pathContains(co.path, path)) continue;
    const norm = normalizeRemoteUrl(co.remote_url);
    if (!norm || !knownRemotes.has(norm)) continue;
    if (co.path.length > bestLen) {
      bestLen = co.path.length;
      bestRemote = norm;
    }
  }
  if (!bestRemote) return null;
  const matched = projectsByRemote.get(bestRemote);
  if (!matched || matched.size !== 1) return null;
  return matched.values().next().value ?? null;
}

export interface GroupInputs {
  projects: Project[];
  repos: Repo[];
  workers?: Worker[] | Record<string, Worker>;
  tasks: Task[];
  chats: ChatSession[];
  activityOf: (key: string) => SessionActivity | undefined;
}

/**
 * Groups tasks and chats by project with counts and narration. Non-Syre (observed)
 * sessions with no matched project go under "External Agents"; Syre-originated sessions
 * (including Orchestrator and direct agent chats) with no matched project go under "Ad-hoc".
 * Scratch terminals, shells and API-backend chats are not work items.
 */
/** Chat statuses during which a chat is in use whatever its machine reports. */
const CHAT_BUSY = new Set(['starting', 'working', 'awaiting_decision', 'suspended']);

/** A chat is alive while ready, busy, or while its engine is open on its machine (never once dormant/released). */
export function chatAlive(c: ChatSession, workers: Worker[]): boolean {
  if (c.status === 'dormant' || c.status === 'released') return false;
  if (c.status === 'ready' || CHAT_BUSY.has(c.status ?? '')) return true;
  const w = workers.find((x) => x.id === c.worker_id);
  return !!w?.metrics?.open_chats?.includes(c.id);
}

export function groupWork(inp: GroupInputs): ProjectGroup[] {
  const workerList: Worker[] = Array.isArray(inp.workers) ? inp.workers : Object.values(inp.workers ?? {});
  const defaultProj = inp.projects.find((p) => p.is_default) ?? null;
  const defaultKey = defaultProj?.id ?? DEFAULT_WORK_KEY;
  const real = new Map(inp.projects.filter((p) => !p.is_default).map((p) => [p.id, p]));
  const items = new Map<string, WorkItem[]>();
  const add = (key: string, it: WorkItem) => {
    const list = items.get(key);
    if (list) list.push(it);
    else items.set(key, [it]);
  };
  const place = (projectId: string | null | undefined, observed: boolean): string => {
    if (projectId && real.has(projectId)) return projectId;
    return observed ? OTHER_WORK_KEY : defaultKey;
  };

  for (const t of inp.tasks) {
    if (t.origin === 'scratch' || t.agent === 'shell') continue;
    const observed = t.origin === 'external';
    let pid: string | null | undefined = t.project_id;
    if ((!pid || !real.has(pid)) && t.repo_id) {
      const repo = inp.repos.find((r) => r.id === t.repo_id);
      const unambiguous = repo ? unambiguousRepoProjectId(repo) : null;
      if (unambiguous && real.has(unambiguous)) pid = unambiguous;
    }
    if (!pid || !real.has(pid)) {
      // Observed sessions (and tasks dispatched to a path) map by their directory.
      pid = projectForPath(inp.repos, t.worker_id, t.effective_dir || t.workdir, inp.workers) ?? pid;
    }
    const a = inp.activityOf(`task:${t.id}`) ?? activityFromTaskStatus(t);
    const title = taskTitle(t);
    const now = taskNow(t, a);
    add(place(pid, observed), {
      kind: 'task',
      id: t.id,
      sid: t.sid,
      workerId: t.worker_id,
      agent: t.agent,
      title: title.text,
      untitled: title.untitled,
      now: now.text,
      nowSource: now.source,
      nowTitle: nowTitle(a),
      settlement: a.settlement || (t.summary ? extractLastParagraph(t.summary) : undefined),
      issueId: t.issue_id || undefined,
      issueTitle: t.issue_title || undefined,
      activity: a,
      bucket: bucketOf(a, t.status),
      observed,
      continuedInId: t.continued_in_task_id || undefined,
      alive: !TERMINAL_TASK.has(t.status),
      createdAt: t.created_at,
    });
  }
  for (const c of inp.chats) {
    if (c.backend !== 'agent') continue;
    const a = inp.activityOf(`chat:${c.id}`) ?? activityFromChatStatus(c);
    const now = chatNow(c, a);
    const title = chatTitle(c);
    let pid: string | null | undefined = c.project_id;
    if (!pid || !real.has(pid)) {
      pid = projectForPath(inp.repos, c.worker_id, c.cwd, inp.workers) ?? pid;
    }
    add(place(pid, false), {
      kind: 'chat',
      id: c.id,
      sid: c.sid,
      workerId: c.worker_id ?? '',
      agent: c.agent ?? '',
      title: title.text,
      untitled: title.untitled,
      now: now.text,
      nowSource: now.source,
      nowTitle: nowTitle(a),
      settlement: a.settlement || undefined,
      activity: a,
      bucket: bucketOf(a),
      observed: false,
      alive: chatAlive(c, workerList),
      createdAt: c.created_at,
    });
  }

  const groups: ProjectGroup[] = [];
  for (const [key, list] of items) {
    list.sort(byAttention);
    const counts = emptyCounts();
    for (const it of list) {
      counts[it.bucket]++;
      if (it.activity.state === 'error') counts.failed++;
    }
    const project =
      key === OTHER_WORK_KEY ? null : key === defaultKey ? defaultProj : (real.get(key) ?? null);
    const name =
      key === OTHER_WORK_KEY ? OTHER_WORK_NAME : key === defaultKey ? (defaultProj?.name || DEFAULT_WORK_NAME) : (project?.name ?? OTHER_WORK_NAME);
    const head = headlineFor(project, list, counts);
    groups.push({ key, projectId: project?.id ?? null, name, headline: head.text, headlineSource: head.source, counts, items: list });
  }
  // Projects needing the user first, then the busiest; "External Agents" last.
  groups.sort((a, b) => {
    if ((a.key === OTHER_WORK_KEY) !== (b.key === OTHER_WORK_KEY)) return a.key === OTHER_WORK_KEY ? 1 : -1;
    if (a.counts.awaiting_decision !== b.counts.awaiting_decision) return b.counts.awaiting_decision - a.counts.awaiting_decision;
    if (a.counts.running !== b.counts.running) return b.counts.running - a.counts.running;
    return a.name.localeCompare(b.name);
  });
  return groups;
}

const BUCKET_RANK: Record<WorkBucket, number> = { awaiting_decision: 0, running: 1, blocked: 2, queued: 3, done: 4 };

function byAttention(a: WorkItem, b: WorkItem): number {
  const r = BUCKET_RANK[a.bucket] - BUCKET_RANK[b.bucket];
  if (r !== 0) return r;
  return Date.parse(b.createdAt || '') - Date.parse(a.createdAt || '') || a.id.localeCompare(b.id);
}

/** The project's headline: the orchestrator's, else the most pressing item, else counts. */
export function headlineFor(project: Project | null, items: WorkItem[], counts: WorkCounts): { text: string; source: NarrationSource } {
  if (project?.headline?.trim()) return { text: firstLine(project.headline, 140), source: 'orchestrator' };
  const lead = items.find((i) => i.bucket === 'awaiting_decision') ?? items.find((i) => i.bucket === 'running');
  if (lead) {
    const src: NarrationSource = lead.issueTitle ? 'issue' : 'title';
    const what = lead.issueTitle ? `${lead.issueId ? lead.issueId + ' ' : ''}${lead.issueTitle}` : lead.title;
    return { text: firstLine(lead.bucket === 'awaiting_decision' ? `Decisions: ${what}` : `Working on ${what}`, 140), source: src };
  }
  const parts: string[] = [];
  if (counts.queued) parts.push(`${counts.queued} queued`);
  if (counts.blocked) parts.push(`${counts.blocked} blocked`);
  if (counts.done) parts.push(`${counts.done} done`);
  if (parts.length) return { text: parts.join(' · '), source: 'counts' };
  return { text: project ? project.name : 'Sessions not tied to a project', source: 'project' };
}
