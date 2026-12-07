import { For, Match, Show, Switch, createEffect, createMemo, createSignal, flush } from 'solid-js';
import { useApp } from '../../core/app-context';
import { issueLabel, issueMatchesId } from '../../core/models/issue-label';
import {
  type Issue,
  type Project,
  type Repo,
  type SessionKind,
  repoBelongsToProject,
} from '../../core/models/syre.models';
import { usePhoneSignal } from '../../views/media';
import { Icon } from '../Icon';
import { IssueId } from '../IssueId';
import { MachineTargetPicker } from '../machines/MachineTargetPicker';
import { diskSpace } from '../machines/machine-specs';
import {
  type PhoneScreen,
  type WorkContext,
  type WorkContextSelection,
  type WorkStep,
  checkoutPath,
  defaultBranch,
  guessProject,
  hasRepo,
  knownSteps,
  machineForRepo,
  parseTypedRepo,
  phoneBack,
  phoneNext,
  phoneRows,
  phoneScreenAt,
  phoneScreens,
  phoneViews,
  recentProjectIds,
  searchWorkItems,
  stepViews,
  summarySegments,
} from './work-context-logic';

const STEP_NAME: Record<'project' | 'work' | 'repo', string> = {
  project: 'project',
  work: 'work item',
  repo: 'repo',
};

const SCREEN_NAME: Record<PhoneScreen, string> = {
  project: 'Project',
  work: 'Work item',
  repo: 'Repo',
  final: 'Branch and where',
};

export interface WorkContextBarProps {
  /** What the entry point knows; steps already answered collapse into the summary line. */
  context?: Partial<WorkContext>;
  /** Session-defaults machine, used when neither the context nor a repo checkout picks one. */
  defaultWorkerId?: string;
  kind?: SessionKind;
  onSelectionChange?: (selection: WorkContextSelection) => void;
  /** Optional phone-wizard screen observer (e.g. parent hides Start until `screen === 'final'`). */
  onScreenChange?: (screen: PhoneScreen) => void;
  class?: string;
}

/**
 * The work context of a new session: project, work item, repo(s), branch / checkout, and machine.
 * Steps already answered by `props.context` collapse into an editable summary breadcrumb at the top.
 * On phone viewports, steps paginate one screen at a time with Back and Next controls.
 */
export function WorkContextBar(props: WorkContextBarProps) {
  const app = useApp();
  const fleet = app.fleet;
  const issuesStore = app.issues;
  const phone = usePhoneSignal();

  let stepsEl: HTMLDivElement | undefined;

  const [projectPick, setProjectPick] = createSignal<string | null>(null);
  const [workPick, setWorkPick] = createSignal<{ issueId: string; newTaskTitle: string } | null>(null);
  const [repoPick, setRepoPick] = createSignal<{ repoIds: string[]; paths: string[] } | null>(null);
  const [branchPick, setBranchPick] = createSignal<string | null>(null);
  const [workerPick, setWorkerPick] = createSignal<string | null>(null);
  const [checkout, setCheckout] = createSignal(true);
  const [editing, setEditing] = createSignal<ReadonlySet<WorkStep>>(new Set());

  const [at, setAt] = createSignal<PhoneScreen | null>(null);
  const [reopened, setReopened] = createSignal<ReadonlySet<WorkStep>>(new Set());

  const [workQuery, setWorkQuery] = createSignal('');
  const [repoDraft, setRepoDraft] = createSignal('');
  const [repoError, setRepoError] = createSignal('');
  const [bindings, setBindings] = createSignal<Record<string, string[]>>({});
  const [fetchedTick, setFetchedTick] = createSignal(0);

  const fetched = new Map<string, Issue>();
  const loadingIssues = new Set<string>();

  const ctx = createMemo<Partial<WorkContext>>(() => props.context ?? {});
  const kind = createMemo<SessionKind>(() => props.kind ?? 'chat');
  const defaultWorkerId = createMemo(() => props.defaultWorkerId ?? '');

  const issueById = (id: string): Issue | null => {
    if (!id) return null;
    fetchedTick();
    return issuesStore.bySid(id) ?? fetched.get(id) ?? null;
  };

  const loadIssue = async (id: string) => {
    if (!id || loadingIssues.has(id)) return;
    loadingIssues.add(id);
    try {
      const res = await app.api.getIssue(id);
      if (!res?.issue) return;
      fetched.set(id, res.issue);
      setFetchedTick((n) => n + 1);
      const repoIds = (res.repo_bindings ?? []).map((b) => b.repo_id);
      setBindings((m) => ({ ...m, [id]: repoIds, [res.issue.id]: repoIds }));
    } catch {
      // No bindings: the project's repos stand in.
    }
  };

  const projects = createMemo<Project[]>(() => {
    const repos = fleet.repos();
    const issues = issuesStore.issues();
    return fleet
      .projects()
      .filter(
        (p) =>
          !p.is_default ||
          repos.some((r) => r.project_ids.includes(p.id)) ||
          issues.some((t) => t.project_id === p.id),
      );
  });

  const recent = createMemo(() => {
    const byId = new Map(projects().map((p) => [p.id, p]));
    return recentProjectIds(fleet.tasks(), fleet.projects())
      .map((id) => byId.get(id))
      .filter((p): p is Project => !!p);
  });

  const ctxIssue = createMemo(() => issueById(ctx().issueId ?? ''));

  const projectId = createMemo(() => {
    const pick = projectPick();
    if (pick !== null) return pick;
    return guessProject(ctx(), {
      issue: ctxIssue(),
      repos: fleet.repos(),
      recent: recent().map((p) => p.id),
    });
  });

  const project = createMemo(() => fleet.projects().find((p) => p.id === projectId()) ?? null);

  const projectPrefix = createMemo(() => {
    const ext = issuesStore.issues().find((t) => t.project_id === projectId())?.external_id ?? '';
    const dash = ext.indexOf('-');
    return dash > 0 ? ext.slice(0, dash + 1) : 'issues';
  });

  const issueId = createMemo(() =>
    projectId() ? (workPick()?.issueId ?? ctx().issueId ?? '') : '',
  );
  const newTaskTitle = createMemo(() =>
    projectId() ? (workPick()?.newTaskTitle ?? ctx().newTaskTitle ?? '').trim() : '',
  );
  const issue = createMemo(() => issueById(issueId()));

  const projectRepos = createMemo(() =>
    fleet.repos().filter((r) => repoBelongsToProject(r, projectId())),
  );

  const candidateRepos = createMemo<Repo[]>(() => {
    if (!projectId()) return [];
    const bound = bindings()[issueId()] ?? [];
    const repos = fleet.repos();
    const fromBindings = bound
      .map((id) => repos.find((r) => r.id === id))
      .filter((r): r is Repo => !!r);
    return fromBindings.length > 0 ? fromBindings : projectRepos();
  });

  const ctxCandidateIds = createMemo(() => {
    const c = ctx();
    const bound = bindings()[c.issueId ?? ''] ?? [];
    if (bound.length > 0) return bound;
    const pid = guessProject(c, { issue: ctxIssue(), repos: fleet.repos(), recent: [] });
    return pid ? fleet.repos().filter((r) => repoBelongsToProject(r, pid)).map((r) => r.id) : [];
  });

  const known = createMemo(() => knownSteps(ctx(), ctxCandidateIds()));

  const fromContext = createMemo(() => {
    const c = ctx();
    const pick = projectPick();
    if (
      pick !== null &&
      pick !== guessProject(c, { issue: ctxIssue(), repos: fleet.repos(), recent: [] })
    ) {
      return false;
    }
    const work = workPick();
    return (
      !work ||
      (work.issueId === (c.issueId ?? '') && work.newTaskTitle === (c.newTaskTitle ?? ''))
    );
  });

  const repoIds = createMemo<string[]>(() => {
    const pick = repoPick();
    if (pick) return pick.repoIds;
    const c = ctx();
    if (fromContext() && ((c.repoIds?.length ?? 0) > 0 || (c.paths?.length ?? 0) > 0)) {
      return c.repoIds ?? [];
    }
    const cands = candidateRepos();
    return cands.length === 1 ? [cands[0].id] : [];
  });

  const paths = createMemo<string[]>(() => {
    const pick = repoPick();
    if (pick) return pick.paths;
    return fromContext() ? (ctx().paths ?? []) : [];
  });

  const selectedRepos = createMemo(() => {
    const repos = fleet.repos();
    return repoIds()
      .map((id) => repos.find((r) => r.id === id))
      .filter((r): r is Repo => !!r);
  });

  const branch = createMemo(() => {
    const pick = branchPick();
    if (pick !== null) return pick;
    const c = ctx();
    if (c.branch !== undefined && fromContext()) return c.branch;
    const proj = fleet.projects().find((p) => p.id === projectId());
    const settings = fleet.settings();
    return defaultBranch(issue(), newTaskTitle(), {
      template: proj?.branch_template || settings.branch_template || '',
      user: settings.branch_user,
      projectName: proj?.name,
    });
  });

  const workerId = createMemo(() => {
    const pick = workerPick();
    if (pick !== null) return pick;
    const c = ctx().workerId;
    if (c) return c;
    return machineForRepo(fleet.workers(), selectedRepos()[0], defaultWorkerId());
  });

  const worker = createMemo(() => fleet.workersById()[workerId()]);

  const cwd = createMemo(() => {
    const repo = selectedRepos()[0];
    const typed = paths()[0]?.trim() ?? '';
    if (repo) return checkoutPath(worker(), repo) || typed;
    return typed || '~';
  });

  const problem = createMemo(() => {
    const repo = selectedRepos()[0];
    if (repo && !cwd()) {
      const elsewhere = fleet
        .workers()
        .filter((w) => w.status === 'online' && !!checkoutPath(w, repo))
        .map((w) => w.name);
      const hint = elsewhere.length
        ? `${elsewhere.slice(0, 3).join(', ')} ${elsewhere.length === 1 ? 'has' : 'have'} one; pick it, or type its folder.`
        : 'Type its folder, or pick a machine that has one.';
      return `No checkout of ${repo.name} on ${worker()?.name || 'this machine'}. ${hint}`;
    }
    return '';
  });

  const views = createMemo(() => {
    const ed = problem() ? new Set([...editing(), 'repo' as const]) : editing();
    return stepViews(
      { projectId: projectId(), repoIds: repoIds(), paths: paths() },
      known(),
      ed,
    );
  });

  const repoImplied = createMemo(
    () => (!!issueId() || !!newTaskTitle()) && candidateRepos().length === 1,
  );

  const screens = createMemo(() => {
    const asked = stepViews(
      { projectId: projectId(), repoIds: repoIds(), paths: paths() },
      known(),
      editing(),
    );
    return phoneScreens(asked, { repoImplied: repoImplied(), reopened: reopened() });
  });

  const screen = createMemo(() => phoneScreenAt(screens(), at()));
  const canBack = createMemo(() => phoneBack(screens(), screen()) !== null);

  const rows = createMemo(() => {
    const v = views();
    if (!phone()) {
      return {
        project: v.project === 'row',
        work: v.work === 'row',
        repo: v.repo === 'row',
        branch: v.branch === 'row',
        where: true,
      };
    }
    return phoneRows(v, screens(), screen(), !!problem());
  });

  const phoneProjects = createMemo(() => {
    const rec = recent();
    return [...rec, ...projects().filter((p) => !rec.includes(p))];
  });

  const summary = createMemo(() =>
    summarySegments(
      phone() ? phoneViews(views(), screens(), screen(), !!problem()) : views(),
      {
        project: project(),
        issue: issue(),
        newTaskTitle: newTaskTitle(),
        repos: selectedRepos(),
        paths: paths(),
      },
    ),
  );

  const workMatches = createMemo(() =>
    searchWorkItems(issuesStore.issues(), projectId(), workQuery(), 6),
  );

  const whereHint = createMemo(() => {
    const p = problem();
    if (p) return p;
    const w = worker();
    const free = w ? diskSpace(w)?.free : undefined;
    const freeText = free ? `${Math.round(free)} GB free` : '';
    const repo = selectedRepos()[0];
    const local = repo && checkoutPath(worker(), repo);
    const parts = [
      local
        ? selectedRepos().length > 1
          ? `starts in ${repo.name}'s checkout`
          : 'checkout here'
        : '',
      freeText,
    ].filter(Boolean);
    return parts.join(' · ');
  });

  const selection = createMemo<WorkContextSelection>(() => ({
    projectId: projectId(),
    issueId: issueId() || undefined,
    newTaskTitle: newTaskTitle() || undefined,
    repoIds: repoIds(),
    paths: paths(),
    branch: hasRepo({ repoIds: repoIds(), paths: paths() }) ? branch() : '',
    checkout: checkout(),
    workerId: workerId() || undefined,
    kind: kind(),
    cwd: cwd() || '~',
    problem: problem(),
  }));

  createEffect(
    () => selection(),
    (sel) => {
      props.onSelectionChange?.(sel);
    },
  );

  createEffect(
    () => screen(),
    (sc) => {
      props.onScreenChange?.(sc);
    },
  );

  createEffect(
    () => ctx().checkout,
    (co) => {
      if (co === false) setCheckout(false);
    },
  );

  createEffect(
    () => [ctx().issueId ?? '', issueId()].filter(Boolean),
    (ids) => {
      for (const id of ids) void loadIssue(id);
    },
  );

  const editStep = (step: WorkStep) => {
    setEditing((s) => new Set([...s, step]));
  };

  const editAll = () => {
    setEditing(new Set<WorkStep>(['project', 'work', 'repo']));
  };

  const moveTo = (sc: PhoneScreen) => {
    setAt(sc);
    setTimeout(() => stepsEl?.focus({ preventScroll: false }));
  };

  const next = () => {
    moveTo(phoneNext(screens(), screen()));
  };

  const back = () => {
    const prev = phoneBack(screens(), screen());
    if (prev) moveTo(prev);
  };

  const summaryTap = (step: WorkStep) => {
    if (!phone()) {
      editStep(step);
      return;
    }
    if (views()[step] === 'summary') editStep(step);
    setReopened((s) => new Set([...s, step]));
    moveTo(step as PhoneScreen);
  };

  const pickProject = (id: string) => {
    if (id === projectId()) return;
    setProjectPick(id);
    setWorkPick({ issueId: '', newTaskTitle: '' });
    setRepoPick(null);
    setBranchPick(null);
    setWorkQuery('');
    setRepoError('');
    setEditing((s) => new Set([...s, 'project', 'work', 'repo']));
  };

  const chooseProject = (id: string) => {
    pickProject(id);
    if (phone()) {
      flush();
      next();
    }
  };

  const afterWorkChange = () => {
    setWorkQuery('');
    setRepoPick(null);
    setBranchPick(null);
    setEditing((s) => new Set([...s, 'work', 'repo']));
  };

  const pickIssue = (id: string) => {
    setWorkPick({ issueId: id, newTaskTitle: '' });
    afterWorkChange();
    if (phone()) {
      flush();
      next();
    }
  };

  const pickNewTask = () => {
    const line = workQuery().trim();
    if (!line) return;
    setWorkPick({ issueId: '', newTaskTitle: line });
    afterWorkChange();
    if (phone()) {
      flush();
      next();
    }
  };

  const pickFirstWork = () => {
    const q = workQuery().trim().toLowerCase();
    if (!q) return;
    const matches = workMatches();
    const exact = matches.find((t) => issueMatchesId(t, q));
    if (exact) pickIssue(exact.id);
    else if (matches.length === 1) pickIssue(matches[0].id);
    else pickNewTask();
  };

  const clearWork = () => {
    setWorkPick({ issueId: '', newTaskTitle: '' });
    afterWorkChange();
  };

  const toggleRepo = (id: string) => {
    const ids = repoIds();
    const nextIds = ids.includes(id) ? ids.filter((x) => x !== id) : [...ids, id];
    setRepoPick({ repoIds: nextIds, paths: paths() });
  };

  const removePath = (p: string) => {
    setRepoPick({ repoIds: repoIds(), paths: paths().filter((x) => x !== p) });
  };

  const addTyped = () => {
    const raw = repoDraft().trim();
    if (!raw) return;
    const typed = parseTypedRepo(raw, {
      repos: projectId() ? projectRepos() : [],
      workers: fleet.workers(),
      projectName: project()?.name,
    });
    if (typed.kind === 'unknown') {
      setRepoError(typed.error);
      return;
    }
    if (typed.kind === 'repo') {
      const ids = repoIds();
      setRepoPick({
        repoIds: ids.includes(typed.repoId) ? ids : [...ids, typed.repoId],
        paths: paths(),
      });
    } else {
      const ps = paths();
      setRepoPick({
        repoIds: repoIds(),
        paths: ps.includes(typed.path) ? ps : [...ps, typed.path],
      });
      if (typed.workerId) setWorkerPick(typed.workerId);
    }
    setRepoDraft('');
    setRepoError('');
  };

  return (
    <div class={props.class}>
      <Show when={summary().length > 0}>
        <div
          class="flex flex-wrap items-center gap-1 pb-1 fs-12.5"
          data-testid="wc-summary"
          aria-label="Work context"
        >
          <For each={summary()}>
            {(s, i) => (
              <>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm max-w-full"
                  data-testid={`wc-summary-${s.step}`}
                  aria-label={`Change ${STEP_NAME[s.step]}: ${s.label}`}
                  onClick={() => summaryTap(s.step)}
                >
                  <span class="truncate text-[var(--sy-text)]">{s.label}</span>
                </button>
                <Show when={i() < summary().length - 1}>
                  <Icon name="chevron-right" size={12} class="text-[var(--sy-text-muted)]" />
                </Show>
              </>
            )}
          </For>
          <Show when={!phone()}>
            <span class="flex-1" />
            <button type="button" class="sy-btn sy-btn-sm" data-testid="wc-edit" onClick={editAll}>
              Edit
            </button>
          </Show>
        </div>
      </Show>

      <div
        ref={(el) => {
          stepsEl = el;
        }}
        data-wc-steps=""
        class="grid grid-cols-1 md:grid-cols-[5.5rem_minmax(0,1fr)] items-start gap-x-3 gap-y-1.5 md:gap-y-3 fs-12 focus:outline-none"
        data-testid={phone() ? `wc-screen-${screen()}` : undefined}
        tabindex={phone() ? -1 : undefined}
        role={phone() ? 'group' : undefined}
        aria-label={
          phone()
            ? screen() === 'repo' && !projectId()
              ? 'Folder'
              : SCREEN_NAME[screen()]
            : undefined
        }
      >
        {/* Project row */}
        <Switch>
          <Match when={rows().project && phone()}>
            <span id="wc-project-label" class="fs-11.5 text-[var(--sy-text-muted)]">
              Project
            </span>
            <div
              class="flex flex-col min-w-0"
              role="group"
              aria-labelledby="wc-project-label"
              data-testid="wc-project-row"
            >
              <For each={phoneProjects()}>
                {(p) => (
                  <button
                    type="button"
                    class="sy-menu-item items-center"
                    data-testid={`wc-project-${p.id}`}
                    aria-pressed={p.id === projectId() ? 'true' : 'false'}
                    onClick={() => chooseProject(p.id)}
                  >
                    <Icon name="chevron-right" size={12} class="text-[var(--sy-text-muted)] shrink-0" />
                    <span class="truncate">{p.name}</span>
                    <Show when={p.id === projectId()}>
                      <Icon name="check" size={12} class="ml-auto shrink-0" />
                    </Show>
                  </button>
                )}
              </For>
              <button
                type="button"
                class="sy-menu-item items-center"
                data-testid="wc-project-none"
                aria-pressed={projectId() === '' ? 'true' : 'false'}
                onClick={() => chooseProject('')}
              >
                <Icon name="chevron-right" size={12} class="text-[var(--sy-text-muted)] shrink-0" />
                <span class="truncate">No project (shell)</span>
                <Show when={projectId() === ''}>
                  <Icon name="check" size={12} class="ml-auto shrink-0" />
                </Show>
              </button>
            </div>
          </Match>

          <Match when={rows().project}>
            <label for="wc-project" class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]">
              Project
            </label>
            <div class="flex flex-wrap items-center gap-2 min-w-0" data-testid="wc-project-row">
              <select
                id="wc-project"
                class="sy-field sy-field-sm min-w-[12rem]"
                data-testid="wc-project"
                value={projectId()}
                onChange={(ev) => pickProject(ev.currentTarget.value)}
              >
                <option value="" selected={projectId() === ''}>
                  No project
                </option>
                <For each={projects()}>
                  {(p) => (
                    <option value={p.id} selected={p.id === projectId()}>
                      {p.name}
                    </option>
                  )}
                </For>
              </select>
              <Show when={recent().length > 0}>
                <span class="flex flex-wrap items-center gap-1 fs-11.5 text-[var(--sy-text-muted)]">
                  Recent:
                  <For each={recent()}>
                    {(p) => (
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        aria-pressed={p.id === projectId() ? 'true' : 'false'}
                        onClick={() => pickProject(p.id)}
                      >
                        {p.name}
                      </button>
                    )}
                  </For>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    aria-pressed={projectId() === '' ? 'true' : 'false'}
                    onClick={() => pickProject('')}
                  >
                    none
                  </button>
                </span>
              </Show>
            </div>
          </Match>
        </Switch>

        {/* Work row */}
        <Show when={rows().work}>
          <label for="wc-work" class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]">
            Work
          </label>
          <div class="min-w-0 space-y-1" data-testid="wc-work-row">
            <Switch
              fallback={
                <>
                  <input
                    id="wc-work"
                    type="text"
                    class="sy-field sy-field-sm w-full"
                    data-testid="wc-work"
                    placeholder={`Search ${projectPrefix()}… or type a new task`}
                    autocomplete="off"
                    value={workQuery()}
                    onInput={(ev) => setWorkQuery(ev.currentTarget.value)}
                    onKeyDown={(ev) => {
                      if (ev.key === 'Enter') {
                        ev.preventDefault();
                        pickFirstWork();
                      }
                    }}
                  />
                  <div class="flex flex-col" role="list" aria-label="Work items" data-testid="wc-work-options">
                    <For each={workMatches()}>
                      {(t) => (
                        <button
                          type="button"
                          role="listitem"
                          class="sy-menu-item items-center py-1"
                          data-testid={`wc-work-${t.sid}`}
                          onClick={() => pickIssue(t.id)}
                        >
                          <IssueId class="fs-11.5 text-[var(--sy-text-secondary)]" issue={t} />
                          <span class="truncate">{t.title}</span>
                          <span class="ml-auto fs-11 text-[var(--sy-text-muted)] shrink-0">
                            {t.kind}
                          </span>
                        </button>
                      )}
                    </For>
                    <Show when={workQuery().trim()}>
                      <button
                        type="button"
                        role="listitem"
                        class="sy-menu-item items-center py-1"
                        data-testid="wc-new-task"
                        onClick={pickNewTask}
                      >
                        <Icon name="plus" size={12} />
                        <span class="truncate">New task: “{workQuery().trim()}”</span>
                      </button>
                    </Show>
                  </div>
                </>
              }
            >
              <Match when={issue()}>
                {(t) => (
                  <div class="flex items-center gap-2 min-w-0" data-testid="wc-work-picked">
                    <span class="font-mono-ide text-[var(--sy-text-secondary)]">
                      {issueLabel(t())}
                    </span>
                    <span class="truncate text-[var(--sy-text)]">{t().title}</span>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      aria-label="Change work item"
                      onClick={clearWork}
                    >
                      Change
                    </button>
                  </div>
                )}
              </Match>
              <Match when={newTaskTitle()}>
                {(title) => (
                  <div class="flex items-center gap-2 min-w-0" data-testid="wc-work-picked">
                    <span class="text-[var(--sy-text-muted)]">New task:</span>
                    <span class="truncate text-[var(--sy-text)]">{title()}</span>
                    <button
                      type="button"
                      class="sy-btn sy-btn-sm"
                      aria-label="Change work item"
                      onClick={clearWork}
                    >
                      Change
                    </button>
                  </div>
                )}
              </Match>
            </Switch>
          </div>
        </Show>

        {/* Repo / Folder row */}
        <Show when={rows().repo}>
          <label for="wc-repo-input" class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]">
            {projectId() ? 'Repo' : 'Folder'}
          </label>
          <div class="min-w-0 space-y-1" data-testid="wc-repo-row">
            <div class="flex flex-wrap items-center gap-1">
              <For each={candidateRepos()}>
                {(r) => (
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    data-testid={`wc-repo-${r.name}`}
                    aria-pressed={repoIds().includes(r.id) ? 'true' : 'false'}
                    onClick={() => toggleRepo(r.id)}
                  >
                    <Icon name="git-branch" size={12} />
                    {r.name}
                  </button>
                )}
              </For>
              <For each={paths()}>
                {(p) => (
                  <span class="sy-btn sy-btn-sm" aria-pressed="true" data-testid={`wc-path-${p}`}>
                    <Icon name="folder" size={12} />
                    <span class="font-mono-ide max-w-[16rem] truncate">{p}</span>
                    <button
                      type="button"
                      class="sy-icon-btn sy-icon-btn-sm"
                      aria-label={`Remove ${p}`}
                      onClick={() => removePath(p)}
                    >
                      <Icon name="close" size={11} />
                    </button>
                  </span>
                )}
              </For>
              <input
                id="wc-repo-input"
                type="text"
                class="sy-field sy-field-sm font-mono-ide flex-1 min-w-[12rem]"
                data-testid="wc-repo-input"
                placeholder={
                  projectId()
                    ? 'path, URL or ssh://…'
                    : 'Home folder, or a path or ssh://machine/dir'
                }
                autocomplete="off"
                value={repoDraft()}
                onInput={(ev) => {
                  setRepoDraft(ev.currentTarget.value);
                  setRepoError('');
                }}
                onKeyDown={(ev) => {
                  if (ev.key === 'Enter') {
                    ev.preventDefault();
                    addTyped();
                  }
                }}
                onBlur={addTyped}
              />
            </div>
            <Show when={repoError()}>
              {(err) => (
                <p
                  class="m-0 fs-11.5 text-[var(--sy-amber)]"
                  role="alert"
                  data-testid="wc-repo-error"
                >
                  {err()}
                </p>
              )}
            </Show>
          </div>
        </Show>

        {/* Branch row */}
        <Show when={rows().branch}>
          <label for="wc-branch" class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]">
            Branch
          </label>
          <div class="flex flex-wrap items-center gap-3 min-w-0" data-testid="wc-branch-row">
            <input
              id="wc-branch"
              type="text"
              class="sy-field sy-field-sm font-mono-ide flex-1 min-w-[16rem]"
              data-testid="wc-branch"
              placeholder="feat/my-branch"
              autocomplete="off"
              disabled={!checkout()}
              value={branch()}
              onInput={(ev) => setBranchPick(ev.currentTarget.value)}
            />
            <label class="flex items-center gap-1.5 cursor-pointer text-[var(--sy-text-secondary)]">
              <input
                type="checkbox"
                class="accent-[#6d8fbf]"
                data-testid="wc-no-checkout"
                checked={!checkout()}
                onChange={(ev) => setCheckout(!ev.currentTarget.checked)}
              />
              No Syre checkout (work in your own)
            </label>
          </div>
        </Show>

        {/* Where row */}
        <Show when={rows().where}>
          <span class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]" id="wc-where-label">
            Where
          </span>
          <div
            class="flex flex-wrap items-center gap-2 min-w-0"
            data-testid="wc-where-row"
            aria-labelledby="wc-where-label"
            role="group"
          >
            <MachineTargetPicker
              mode="host"
              workerId={workerId()}
              onWorkerChange={(id) => setWorkerPick(id)}
            />
            <Show when={whereHint()}>
              {(hint) => (
                <span
                  class={[
                    'fs-11.5',
                    {
                      'text-[var(--sy-text-muted)]': !problem(),
                      'text-[var(--sy-amber)]': !!problem(),
                    },
                  ]}
                  data-testid="wc-where-hint"
                >
                  {hint()}
                </span>
              )}
            </Show>
          </div>
        </Show>
      </div>

      <Show when={phone() && screen() !== 'final'}>
        <div class="flex gap-2 pt-4" data-testid="wc-nav">
          <Show when={canBack()}>
            <button type="button" class="sy-btn" data-testid="wc-back" onClick={back}>
              Back
            </button>
          </Show>
          <button
            type="button"
            class="sy-btn sy-btn-primary flex-1"
            data-testid="wc-next"
            onClick={next}
          >
            Next
          </button>
        </div>
      </Show>
    </div>
  );
}

export default WorkContextBar;
