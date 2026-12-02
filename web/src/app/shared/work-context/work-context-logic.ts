import { DispatchTaskRequest, Project, Repo, SessionKind, Task, Ticket, TicketKind, Worker, unambiguousRepoProjectId } from '../../core/models/syre.models';
import { normalizeRemoteUrl } from '../../core/state/activity-logic';
import { ticketLabel, ticketRef } from '../../core/models/ticket-label';
import { renderBranch } from './branch-template';

/**
 * The work context of a new session (docs/design/work-context.md): which project, work
 * item, repo(s), branch and machine it is for. Entry points fill in what they know;
 * `<sy-work-context>` asks for the rest.
 *
 * `projectId: ''` means "No project" was chosen; `undefined` means the entry point
 * doesn't know.
 */
export interface WorkContext {
  projectId?: string;
  ticketId?: string;
  /** A new task typed as one line; SYR-177GB creates the ticket when the session starts. */
  newTaskTitle?: string;
  repoIds: string[];
  /** Folders typed by hand (a path on the machine, or the folder of an ssh://host/dir). */
  paths: string[];
  branch?: string;
  /** Create a worktree on `branch` (false: work in the checkout itself). */
  worktree: boolean;
  workerId?: string;
  kind: SessionKind;
}

/** What `<sy-work-context>` emits: the context, plus where it resolves to on the machine. */
export interface WorkContextSelection extends WorkContext {
  /** The folder the session starts in on the chosen machine ('~' = home). */
  cwd: string;
  /** Why the session can't start from this context yet ('' = it can). */
  problem: string;
}

export type WorkStep = 'project' | 'work' | 'repo' | 'branch' | 'where';
/** How a step shows: answered on the summary line, asked in its own row, or not at all. */
export type StepView = 'summary' | 'row' | 'hidden';

/** The steps the entry point (or the steps before them) already answer. */
export interface KnownSteps {
  project: boolean;
  work: boolean;
  repo: boolean;
}

/**
 * Skip rules. A step is answered when the entry point says so, or when the steps before
 * it are answered and leave exactly one choice:
 * - project: given, or implied by a given ticket or repo;
 * - work item: a given ticket or new task (with a project);
 * - repos: given repos or paths, or the work item is answered and has exactly one
 *   candidate repo (its bindings, else the project's repos).
 */
export function knownSteps(ctx: Partial<WorkContext>, candidateRepoIds: readonly string[]): KnownSteps {
  const project = ctx.projectId !== undefined || !!ctx.ticketId || (ctx.repoIds?.length ?? 0) > 0;
  const noProject = ctx.projectId === '' && !ctx.ticketId && !(ctx.repoIds?.length ?? 0);
  const work = project && !noProject && (!!ctx.ticketId || !!ctx.newTaskTitle?.trim());
  const given = (ctx.repoIds?.length ?? 0) > 0 || (ctx.paths?.length ?? 0) > 0;
  const repo = given || (work && candidateRepoIds.length === 1);
  return { project, work, repo };
}

/** The current answers, as the steps use them. */
export interface StepState {
  projectId: string;
  repoIds: readonly string[];
  paths: readonly string[];
}

/**
 * How each step shows. Answered steps sit on the summary line until the user edits them.
 * With no project there is no work item to pick and no project repos: the repo step
 * becomes a plain folder (home by default). The branch shows only once a repo or folder
 * is known; where (the machine) always shows.
 */
export function stepViews(state: StepState, known: KnownSteps, editing: ReadonlySet<WorkStep>): Record<WorkStep, StepView> {
  const answered = (s: 'project' | 'work' | 'repo') => known[s] && !editing.has(s);
  const hasProject = !!state.projectId;
  return {
    project: answered('project') ? 'summary' : 'row',
    work: !hasProject ? 'hidden' : answered('work') ? 'summary' : 'row',
    repo: answered('repo') ? 'summary' : 'row',
    branch: hasRepo(state) ? 'row' : 'hidden',
    where: 'row',
  };
}

export function hasRepo(state: Pick<StepState, 'repoIds' | 'paths'>): boolean {
  return state.repoIds.length > 0 || state.paths.some((p) => !!p.trim() && p.trim() !== '~');
}

export interface SummarySegment {
  step: 'project' | 'work' | 'repo';
  label: string;
}

/** The summary line: one segment per answered step, in step order ("Syre › SYR-H2N68 … › syre"). */
export function summarySegments(
  views: Record<WorkStep, StepView>,
  parts: { project: Project | null; ticket: Ticket | null; newTaskTitle: string; repos: readonly Repo[]; paths: readonly string[] },
): SummarySegment[] {
  const out: SummarySegment[] = [];
  if (views.project === 'summary') out.push({ step: 'project', label: parts.project?.name || 'No project' });
  if (views.work === 'summary') {
    const label = parts.ticket ? `${ticketLabel(parts.ticket)} ${parts.ticket.title}` : parts.newTaskTitle.trim() ? `New task: ${parts.newTaskTitle.trim()}` : '';
    if (label) out.push({ step: 'work', label });
  }
  if (views.repo === 'summary') {
    const names = [...parts.repos.map((r) => r.name), ...parts.paths.map((p) => (p.trim() === '~' ? 'Home folder' : p.trim()))].filter(Boolean);
    out.push({ step: 'repo', label: names.length ? names.join(', ') : 'Home folder' });
  }
  return out;
}

/**
 * On a phone each step the user is asked gets its own screen, in step order; the last
 * screen holds the branch, where, what and Start. The step logic is the desktop's
 * (`stepViews`): a screen is a step that shows as a row, so steps the entry point
 * answered stay skipped. One more skip: the repo, once the user's work item leaves
 * exactly one candidate (`repoImplied`), unless the user reopened it from the summary.
 */
export type PhoneScreen = 'project' | 'work' | 'repo' | 'final';
const PHONE_ORDER: readonly PhoneScreen[] = ['project', 'work', 'repo', 'final'];

export function phoneScreens(views: Record<WorkStep, StepView>, opts: { repoImplied?: boolean; reopened?: ReadonlySet<WorkStep> } = {}): PhoneScreen[] {
  const skipRepo = !!opts.repoImplied && !opts.reopened?.has('repo');
  const asked = (['project', 'work', 'repo'] as const).filter((s) => views[s] === 'row' && !(s === 'repo' && skipRepo));
  return [...asked, 'final'];
}

/** The screen showing: `at` while it is one, else the next screen after it (null: the first). */
export function phoneScreenAt(screens: readonly PhoneScreen[], at: PhoneScreen | null): PhoneScreen {
  if (at === null) return screens[0] ?? 'final';
  if (screens.includes(at)) return at;
  const from = PHONE_ORDER.indexOf(at);
  return screens.find((s) => PHONE_ORDER.indexOf(s) > from) ?? 'final';
}

/** The screen Next goes to. */
export function phoneNext(screens: readonly PhoneScreen[], at: PhoneScreen): PhoneScreen {
  const i = screens.indexOf(at);
  return screens[Math.min(i + 1, screens.length - 1)] ?? 'final';
}

/** The screen Back goes to (null on the first). */
export function phoneBack(screens: readonly PhoneScreen[], at: PhoneScreen): PhoneScreen | null {
  const i = screens.indexOf(at);
  return i > 0 ? screens[i - 1] : null;
}

/**
 * The views behind the phone's summary line, which grows as you go: steps that are no
 * screen (answered by the entry point, or implied) and the screens before the current
 * one are answered; the current and later ones are not yet.
 */
export function phoneViews(views: Record<WorkStep, StepView>, screens: readonly PhoneScreen[], at: PhoneScreen, repoProblem = false): Record<WorkStep, StepView> {
  const here = PHONE_ORDER.indexOf(at);
  const out = { ...views };
  for (const s of ['project', 'work', 'repo'] as const) {
    if (views[s] === 'hidden') continue;
    const passed = !screens.includes(s) || PHONE_ORDER.indexOf(s) < here;
    out[s] = passed ? 'summary' : 'row';
  }
  if (phoneRows(views, screens, at, repoProblem).repo) out.repo = 'row';
  return out;
}

/**
 * Which rows a phone screen shows: its own step's, and on the last screen the branch and
 * where. A repo with no checkout on the machine (`repoProblem`) that isn't a screen of
 * its own opens on the last screen too, beside the hint that says why, as on desktop.
 */
export function phoneRows(views: Record<WorkStep, StepView>, screens: readonly PhoneScreen[], at: PhoneScreen, repoProblem = false): Record<WorkStep, boolean> {
  const final = at === 'final';
  return {
    project: at === 'project',
    work: at === 'work',
    repo: at === 'repo' || (final && repoProblem && !screens.includes('repo')),
    branch: final && views.branch === 'row',
    where: final,
  };
}

/** feat, bug or chore from the ticket kind (containers and spikes count as features). */
export function branchType(kind: TicketKind): 'feat' | 'bug' | 'chore' {
  if (kind === 'bug') return 'bug';
  if (kind === 'chore') return 'chore';
  return 'feat';
}

/** Lower-case words joined by '-', at most `maxWords` words and `maxLen` characters. */
export function slugify(text: string, maxWords = 4, maxLen = 24): string {
  const words = text
    .toLowerCase()
    .normalize('NFKD')
    .replace(/[̀-ͯ]/g, '')
    .replace(/[^a-z0-9]+/g, ' ')
    .trim()
    .split(/\s+/)
    .filter(Boolean);
  let out = '';
  for (const w of words.slice(0, maxWords)) {
    const next = out ? `${out}-${w}` : w;
    if (next.length > maxLen) {
      if (!out) out = w.slice(0, maxLen);
      break;
    }
    out = next;
  }
  return out;
}

/** What a branch template needs besides the work item (SYR-3XZER). */
export interface BranchTemplateContext {
  /** The project's template, else the fleet's ('' = Syre's default). */
  template?: string;
  user?: string;
  projectName?: string;
  /** For a new task: today; a ticket uses its own creation day. */
  today?: Date;
}

/**
 * The branch a work item suggests. With a template (the project's, else the fleet's;
 * SYR-3XZER) it is the template filled in, as Autopilot fills it (internal/branchtpl).
 * Without one: `<type>/<ticket-ref>` for a ticket (its ID and a short slug of its title,
 * e.g. `feat/syr-h2n68-project-first-new`), a slug of the line for a new task, nothing
 * without a work item.
 */
export function defaultBranch(
  ticket: (Pick<Ticket, 'sid' | 'title' | 'kind'> & Partial<Pick<Ticket, 'created_at' | 'display_id' | 'ref'>>) | null,
  newTaskTitle = '',
  tpl: BranchTemplateContext = {},
): string {
  if (tpl.template?.trim() && (ticket || newTaskTitle.trim())) {
    const day = (d: Date) => `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
    const created = ticket?.created_at ? new Date(ticket.created_at) : null;
    const b = renderBranch(tpl.template, {
      type: ticket ? branchType(ticket.kind) : 'feat',
      ref: ticket ? ticketRef(ticket) : '', // a branch name, not display
      sid: ticket?.sid ?? '',
      slug: ticket ? slugify(ticket.title) : slugify(newTaskTitle),
      user: tpl.user ?? '',
      project: tpl.projectName ? slugify(tpl.projectName) : '',
      date: created && !isNaN(created.getTime()) ? utcDay(created) : day(tpl.today ?? new Date()),
    });
    if (b) return b;
  }
  if (ticket) {
    const ref = [ticket.sid.toLowerCase(), slugify(ticket.title)].filter(Boolean).join('-');
    return `${branchType(ticket.kind)}/${ref}`;
  }
  return slugify(newTaskTitle, 6, 40);
}

/** Tickets of a project matching a search by ref or title; open ones, most recent first. */
export function searchWorkItems(tickets: readonly Ticket[], projectId: string, query: string, limit = 8): Ticket[] {
  const q = query.trim().toLowerCase();
  const closed = new Set(['done', 'canceled']);
  const pool = tickets.filter((t) => t.project_id === projectId && !closed.has(t.status));
  const scored = pool
    .map((t) => {
      // Either ID finds it: the external one people know, or Syre's (SYR-0Q9FS).
      const ids = [t.sid, ticketLabel(t)].map((v) => v.toLowerCase());
      const title = t.title.toLowerCase();
      let score = 0;
      if (!q) score = 1;
      else if (ids.includes(q)) score = 4;
      else if (ids.some((v) => v.startsWith(q))) score = 3;
      else if (title.includes(q)) score = 2;
      else if (ids.some((v) => v.includes(q))) score = 1;
      return { t, score };
    })
    .filter((x) => x.score > 0);
  scored.sort((a, b) => b.score - a.score || (b.t.updated_at || '').localeCompare(a.t.updated_at || ''));
  return scored.slice(0, limit).map((x) => x.t);
}

/** Projects, most recently used first, from the sessions' project ids. */
export function recentProjectIds(tasks: readonly Pick<Task, 'project_id' | 'created_at'>[], projects: readonly Project[], limit = 3): string[] {
  const real = new Set(projects.filter((p) => !p.is_default).map((p) => p.id));
  const sorted = [...tasks].filter((t) => t.project_id && real.has(t.project_id)).sort((a, b) => (b.created_at || '').localeCompare(a.created_at || ''));
  const out: string[] = [];
  for (const t of sorted) {
    if (!out.includes(t.project_id!)) out.push(t.project_id!);
    if (out.length >= limit) break;
  }
  return out;
}

/**
 * The project when the entry point doesn't say: the given ticket's or repo's project,
 * else the most recent session's, else none.
 */
export function guessProject(
  ctx: Partial<WorkContext>,
  deps: { ticket: Ticket | null; repos: readonly Repo[]; recent: readonly string[] },
): string {
  if (ctx.projectId !== undefined) return ctx.projectId;
  if (deps.ticket) return deps.ticket.project_id;
  const repo = deps.repos.find((r) => ctx.repoIds?.includes(r.id));
  const repoProj = repo ? unambiguousRepoProjectId(repo) : null;
  if (repoProj) return repoProj;
  return deps.recent[0] ?? '';
}

/** A machine's checkout of a repo, from its reported facts. */
export function checkoutPath(worker: Worker | undefined, repo: Repo | undefined): string {
  if (!worker || !repo) return '';
  const want = normalizeRemoteUrl(repo.remote_url);
  if (!want) return '';
  return (worker.facts?.checkouts ?? []).find((c) => normalizeRemoteUrl(c.remote_url) === want)?.path ?? '';
}

/**
 * Checkout locality: the preferred machine if it has a checkout of the repo, else the
 * first online machine that has one, else the preferred machine.
 */
export function machineForRepo(workers: readonly Worker[], repo: Repo | undefined, preferredId: string): string {
  if (!repo) return preferredId;
  const preferred = workers.find((w) => w.id === preferredId);
  if (checkoutPath(preferred, repo)) return preferredId;
  const other = workers.find((w) => w.status === 'online' && !!checkoutPath(w, repo));
  return other?.id ?? preferredId;
}

/** What the user typed in the repo step. */
export type TypedRepo =
  | { kind: 'repo'; repoId: string }
  | { kind: 'path'; path: string; workerId?: string }
  | { kind: 'unknown'; error: string };

/**
 * Reads a typed repo: a local path, `ssh://<machine>/dir` (a folder on that machine), or
 * a forge URL, which must be one of the project's repos (sessions don't clone).
 */
export function parseTypedRepo(raw: string, deps: { repos: readonly Repo[]; workers: readonly Worker[]; projectName?: string }): TypedRepo {
  const s = raw.trim();
  if (!s) return { kind: 'unknown', error: '' };
  if (s.startsWith('/') || s.startsWith('~') || s.startsWith('.') || /^[a-zA-Z]:[\\/]/.test(s)) return { kind: 'path', path: s };
  const ssh = /^ssh:\/\/(?:[^@/]+@)?([^/:]+)(?::\d+)?(\/.*)?$/i.exec(s);
  if (ssh) {
    const host = ssh[1].toLowerCase();
    const w = deps.workers.find((x) => x.name.toLowerCase() === host || x.sid.toLowerCase() === host);
    if (w) {
      const dir = ssh[2] || '~';
      // ssh://host/~/src/x is ~/src/x on that machine.
      return { kind: 'path', path: dir.startsWith('/~') ? dir.slice(1) : dir, workerId: w.id };
    }
  }
  const norm = normalizeRemoteUrl(s);
  const repo = deps.repos.find((r) => normalizeRemoteUrl(r.remote_url) === norm || r.name.toLowerCase() === s.toLowerCase());
  if (repo) return { kind: 'repo', repoId: repo.id };
  const where = deps.projectName ? `${deps.projectName}'s repos` : 'a known repo';
  return { kind: 'unknown', error: `${s} isn't one of ${where}. Add it under Projects and repos, or type a folder.` };
}

/** The dispatch fields a work context fills (SessionDispatchRequest → POST /api/sessions). */
export function dispatchFields(
  sel: WorkContextSelection,
): Pick<DispatchTaskRequest, 'worker_selector' | 'project_id' | 'ticket_id' | 'new_task' | 'repo_id' | 'repo_path' | 'branch' | 'use_worktree'> {
  const branch = (sel.branch ?? '').trim();
  const worktree = sel.worktree && !!branch;
  // A new task becomes a ticket when the session starts: the hub creates it with the
  // repo bindings and dispatches on it (SYR-177GB).
  const title = sel.ticketId || !sel.projectId ? '' : (sel.newTaskTitle ?? '').trim();
  return {
    worker_selector: sel.workerId ? { worker_id: sel.workerId } : undefined,
    project_id: sel.projectId || undefined,
    ticket_id: sel.ticketId || undefined,
    new_task: title ? { title, ...(sel.repoIds.length ? { repo_ids: [...sel.repoIds] } : {}) } : undefined,
    repo_id: sel.repoIds[0] || undefined,
    repo_path: sel.cwd.trim() || '~',
    branch: worktree ? branch : undefined,
    use_worktree: worktree,
  };
}

/** YYYY-MM-DD in UTC: the hub formats a ticket's creation day the same way. */
function utcDay(d: Date): string {
  return d.toISOString().slice(0, 10);
}
