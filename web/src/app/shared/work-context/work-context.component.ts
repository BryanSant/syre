import { ChangeDetectionStrategy, Component, ElementRef, computed, effect, inject, input, output, signal, untracked } from '@angular/core';
import { Project, Repo, SessionKind, Issue, repoBelongsToProject } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { IssueStore } from '../../core/state/issue.store';
import { phoneSignal } from '../../views/media';
import { IconComponent } from '../icon.component';
import { IssueIdComponent } from '../issue-id.component';
import { MachineTargetPickerComponent } from '../machines/machine-target-picker.component';
import { diskSpace } from '../machines/machine-specs';
import {
  PhoneScreen,
  WorkContext,
  WorkContextSelection,
  WorkStep,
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
import { issueLabel, issueMatchesId } from '../../core/models/issue-label';

/**
 * The work context of a new session (docs/design/work-context.md, SYR-K4JBS): project,
 * work item, repo(s), branch / worktree and machine. Steps the entry point's `context`
 * already answers collapse into the summary line at the top, where each stays editable.
 * Emits the resolved selection on every change.
 *
 * On a phone (SYR-F74TA) the same steps show one per screen, with Back and Next, and the
 * summary line grows as they are answered; the last screen (`screen() === 'final'`)
 * holds the branch and where, and the dialog adds what and Start below it.
 */
@Component({
  selector: 'sy-work-context',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [IconComponent, IssueIdComponent, MachineTargetPickerComponent],
  template: `
    @if (summary().length > 0) {
      <div class="flex flex-wrap items-center gap-1 pb-1 fs-12.5" data-testid="wc-summary" aria-label="Work context">
        @for (s of summary(); track s.step; let last = $last) {
          <button
            type="button"
            class="sy-btn sy-btn-sm max-w-full"
            [attr.data-testid]="'wc-summary-' + s.step"
            [attr.aria-label]="'Change ' + stepName[s.step] + ': ' + s.label"
            (click)="summaryTap(s.step)"
          >
            <span class="truncate text-[var(--sy-text)]">{{ s.label }}</span>
          </button>
          @if (!last) {
            <app-icon name="chevron-right" [size]="12" class="text-[var(--sy-text-muted)]" />
          }
        }
        @if (!phone()) {
          <span class="flex-1"></span>
          <button type="button" class="sy-btn sy-btn-sm" data-testid="wc-edit" (click)="editAll()">Edit</button>
        }
      </div>
    }

    <div
      data-wc-steps
      class="grid grid-cols-1 md:grid-cols-[5.5rem_minmax(0,1fr)] items-start gap-x-3 gap-y-1.5 md:gap-y-3 fs-12 focus:outline-none"
      [attr.data-testid]="phone() ? 'wc-screen-' + screen() : null"
      [attr.tabindex]="phone() ? -1 : null"
      [attr.role]="phone() ? 'group' : null"
      [attr.aria-label]="phone() ? (screen() === 'repo' && !projectId() ? 'Folder' : screenName[screen()]) : null"
    >
      @if (rows().project && phone()) {
        <span id="wc-project-label" class="fs-11.5 text-[var(--sy-text-muted)]">Project</span>
        <div class="flex flex-col min-w-0" role="group" aria-labelledby="wc-project-label" data-testid="wc-project-row">
          @for (p of phoneProjects(); track p.id) {
            <button
              type="button"
              class="sy-menu-item items-center"
              [attr.data-testid]="'wc-project-' + p.id"
              [attr.aria-pressed]="p.id === projectId()"
              (click)="chooseProject(p.id)"
            >
              <app-icon name="chevron-right" [size]="12" class="text-[var(--sy-text-muted)] shrink-0" />
              <span class="truncate">{{ p.name }}</span>
              @if (p.id === projectId()) {
                <app-icon name="check" [size]="12" class="ml-auto shrink-0" />
              }
            </button>
          }
          <button type="button" class="sy-menu-item items-center" data-testid="wc-project-none" [attr.aria-pressed]="projectId() === ''" (click)="chooseProject('')">
            <app-icon name="chevron-right" [size]="12" class="text-[var(--sy-text-muted)] shrink-0" />
            <span class="truncate">No project (shell)</span>
            @if (projectId() === '') {
              <app-icon name="check" [size]="12" class="ml-auto shrink-0" />
            }
          </button>
        </div>
      } @else if (rows().project) {
        <label for="wc-project" class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]">Project</label>
        <div class="flex flex-wrap items-center gap-2 min-w-0" data-testid="wc-project-row">
          <select
            id="wc-project"
            class="sy-field sy-field-sm min-w-[12rem]"
            data-testid="wc-project"
            [value]="projectId()"
            (change)="pickProject($any($event.target).value)"
          >
            <option value="" [selected]="projectId() === ''">No project</option>
            @for (p of projects(); track p.id) {
              <option [value]="p.id" [selected]="p.id === projectId()">{{ p.name }}</option>
            }
          </select>
          @if (recent().length > 0) {
            <span class="flex flex-wrap items-center gap-1 fs-11.5 text-[var(--sy-text-muted)]">
              Recent:
              @for (p of recent(); track p.id) {
                <button type="button" class="sy-btn sy-btn-sm" [attr.aria-pressed]="p.id === projectId()" (click)="pickProject(p.id)">{{ p.name }}</button>
              }
              <button type="button" class="sy-btn sy-btn-sm" [attr.aria-pressed]="projectId() === ''" (click)="pickProject('')">none</button>
            </span>
          }
        </div>
      }

      @if (rows().work) {
        <label for="wc-work" class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]">Work</label>
        <div class="min-w-0 space-y-1" data-testid="wc-work-row">
          @if (issue(); as t) {
            <div class="flex items-center gap-2 min-w-0" data-testid="wc-work-picked">
              <span class="font-mono-ide text-[var(--sy-text-secondary)]">{{ labelOf(t) }}</span>
              <span class="truncate text-[var(--sy-text)]">{{ t.title }}</span>
              <button type="button" class="sy-btn sy-btn-sm" aria-label="Change work item" (click)="clearWork()">Change</button>
            </div>
          } @else if (newTaskTitle()) {
            <div class="flex items-center gap-2 min-w-0" data-testid="wc-work-picked">
              <span class="text-[var(--sy-text-muted)]">New task:</span>
              <span class="truncate text-[var(--sy-text)]">{{ newTaskTitle() }}</span>
              <button type="button" class="sy-btn sy-btn-sm" aria-label="Change work item" (click)="clearWork()">Change</button>
            </div>
          } @else {
            <input
              id="wc-work"
              type="text"
              class="sy-field sy-field-sm w-full"
              data-testid="wc-work"
              placeholder="Search {{ projectPrefix() }}… or type a new task"
              autocomplete="off"
              [value]="workQuery()"
              (input)="workQuery.set($any($event.target).value)"
              (keydown.enter)="$event.preventDefault(); pickFirstWork()"
            />
            <div class="flex flex-col" role="list" aria-label="Work items" data-testid="wc-work-options">
              @for (t of workMatches(); track t.id) {
                <button type="button" role="listitem" class="sy-menu-item items-center py-1" [attr.data-testid]="'wc-work-' + t.sid" (click)="pickIssue(t.id)">
                  <sy-issue-id class="fs-11.5 text-[var(--sy-text-secondary)]" [issue]="t" />
                  <span class="truncate">{{ t.title }}</span>
                  <span class="ml-auto fs-11 text-[var(--sy-text-muted)] shrink-0">{{ t.kind }}</span>
                </button>
              }
              @if (workQuery().trim()) {
                <button type="button" role="listitem" class="sy-menu-item items-center py-1" data-testid="wc-new-task" (click)="pickNewTask()">
                  <app-icon name="plus" [size]="12" />
                  <span class="truncate">New task: “{{ workQuery().trim() }}”</span>
                </button>
              }
            </div>
          }
        </div>
      }

      @if (rows().repo) {
        <label for="wc-repo-input" class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]">{{ projectId() ? 'Repo' : 'Folder' }}</label>
        <div class="min-w-0 space-y-1" data-testid="wc-repo-row">
          <div class="flex flex-wrap items-center gap-1">
            @for (r of candidateRepos(); track r.id) {
              <button
                type="button"
                class="sy-btn sy-btn-sm"
                [attr.data-testid]="'wc-repo-' + r.name"
                [attr.aria-pressed]="repoIds().includes(r.id)"
                (click)="toggleRepo(r.id)"
              >
                <app-icon name="git-branch" [size]="12" />{{ r.name }}
              </button>
            }
            @for (p of paths(); track p) {
              <span class="sy-btn sy-btn-sm" aria-pressed="true" [attr.data-testid]="'wc-path-' + p">
                <app-icon name="folder" [size]="12" /><span class="font-mono-ide max-w-[16rem] truncate">{{ p }}</span>
                <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Remove ' + p" (click)="removePath(p)">
                  <app-icon name="close" [size]="11" />
                </button>
              </span>
            }
            <input
              id="wc-repo-input"
              type="text"
              class="sy-field sy-field-sm font-mono-ide flex-1 min-w-[12rem]"
              data-testid="wc-repo-input"
              [placeholder]="projectId() ? 'path, URL or ssh://…' : 'Home folder, or a path or ssh://machine/dir'"
              autocomplete="off"
              [value]="repoDraft()"
              (input)="repoDraft.set($any($event.target).value); repoError.set('')"
              (keydown.enter)="$event.preventDefault(); addTyped()"
              (blur)="addTyped()"
            />
          </div>
          @if (repoError()) {
            <p class="m-0 fs-11.5 text-[var(--sy-amber)]" role="alert" data-testid="wc-repo-error">{{ repoError() }}</p>
          }
        </div>
      }

      @if (rows().branch) {
        <label for="wc-branch" class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]">Branch</label>
        <div class="flex flex-wrap items-center gap-3 min-w-0" data-testid="wc-branch-row">
          <input
            id="wc-branch"
            type="text"
            class="sy-field sy-field-sm font-mono-ide flex-1 min-w-[16rem]"
            data-testid="wc-branch"
            placeholder="feat/my-branch"
            autocomplete="off"
            [disabled]="!worktree()"
            [value]="branch()"
            (input)="branchPick.set($any($event.target).value)"
          />
          <label class="flex items-center gap-1.5 cursor-pointer text-[var(--sy-text-secondary)]">
            <input type="checkbox" class="accent-[#6d8fbf]" data-testid="wc-no-worktree" [checked]="!worktree()" (change)="worktree.set(!$any($event.target).checked)" />
            No worktree (work in the checkout)
          </label>
        </div>
      }

      @if (rows().where) {
        <span class="md:pt-1.5 fs-11.5 text-[var(--sy-text-muted)]" id="wc-where-label">Where</span>
        <div class="flex flex-wrap items-center gap-2 min-w-0" data-testid="wc-where-row" aria-labelledby="wc-where-label" role="group">
          <sy-machine-target-picker mode="host" [workerId]="workerId()" (workerChange)="workerPick.set($event)" />
          @if (whereHint()) {
            <span class="fs-11.5" [class.text-[var(--sy-text-muted)]]="!problem()" [class.text-[var(--sy-amber)]]="!!problem()" data-testid="wc-where-hint">{{ whereHint() }}</span>
          }
        </div>
      }
    </div>

    @if (phone() && screen() !== 'final') {
      <div class="flex gap-2 pt-4" data-testid="wc-nav">
        @if (canBack()) {
          <button type="button" class="sy-btn" data-testid="wc-back" (click)="back()">Back</button>
        }
        <button type="button" class="sy-btn sy-btn-primary flex-1" data-testid="wc-next" (click)="next()">Next</button>
      </div>
    }
  `,
})
export class WorkContextComponent {
  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);
  private readonly issues = inject(IssueStore);

  /** What the entry point knows (SYR-AMPHF fills it); read once the dialog opens. */
  readonly context = input<Partial<WorkContext>>({});
  /** The session-defaults machine, used when neither the context nor a repo checkout says. */
  readonly defaultWorkerId = input('');
  readonly kind = input<SessionKind>('chat');
  readonly selectionChange = output<WorkContextSelection>();

  readonly stepName: Record<'project' | 'work' | 'repo', string> = { project: 'project', work: 'work item', repo: 'repo' };
  readonly screenName: Record<PhoneScreen, string> = { project: 'Project', work: 'Work item', repo: 'Repo', final: 'Branch and where' };

  // The user's answers; null = take the context's (or the derived default).
  private readonly projectPick = signal<string | null>(null);
  private readonly workPick = signal<{ issueId: string; newTaskTitle: string } | null>(null);
  private readonly repoPick = signal<{ repoIds: string[]; paths: string[] } | null>(null);
  readonly branchPick = signal<string | null>(null);
  readonly workerPick = signal<string | null>(null);
  readonly worktree = signal(true);
  /** Answered steps the user reopened from the summary line. */
  private readonly editing = signal<ReadonlySet<WorkStep>>(new Set());

  /** Phone layout: one step per screen. */
  readonly phone = phoneSignal();
  /** The phone screen the user moved to (null: the first). */
  private readonly at = signal<PhoneScreen | null>(null);
  /** Steps the user went back to from the phone's summary line. */
  private readonly reopened = signal<ReadonlySet<WorkStep>>(new Set());
  private readonly host = inject<ElementRef<HTMLElement>>(ElementRef);

  readonly workQuery = signal('');
  readonly repoDraft = signal('');
  readonly repoError = signal('');
  /** Repo bindings of issues, by issue id (GET /api/issues/{id}). */
  private readonly bindings = signal<Record<string, string[]>>({});
  private readonly fetched = new Map<string, Issue>();
  private readonly fetchedTick = signal(0);

  /** Projects to pick from: the real ones, plus the default project once it holds work. */
  readonly projects = computed<Project[]>(() => {
    const repos = this.fleet.repos();
    const issues = this.issues.issues();
    return this.fleet.projects().filter((p) => !p.is_default || repos.some((r) => r.project_ids.includes(p.id)) || issues.some((t) => t.project_id === p.id));
  });
  readonly recent = computed(() => {
    const byId = new Map(this.projects().map((p) => [p.id, p]));
    return recentProjectIds(this.fleet.tasks(), this.fleet.projects())
      .map((id) => byId.get(id))
      .filter((p): p is Project => !!p);
  });

  private readonly ctxIssue = computed(() => this.issueById(this.context().issueId ?? ''));

  readonly projectId = computed(() => {
    const pick = this.projectPick();
    if (pick !== null) return pick;
    return guessProject(this.context(), { issue: this.ctxIssue(), repos: this.fleet.repos(), recent: this.recent().map((p) => p.id) });
  });
  readonly project = computed(() => this.fleet.projects().find((p) => p.id === this.projectId()) ?? null);
  readonly projectPrefix = computed(() => {
    const ext = this.issues.issues().find((t) => t.project_id === this.projectId())?.external_id ?? '';
    const dash = ext.indexOf('-');
    return dash > 0 ? ext.slice(0, dash + 1) : 'issues';
  });

  readonly issueId = computed(() => (this.projectId() ? (this.workPick()?.issueId ?? this.context().issueId ?? '') : ''));
  readonly newTaskTitle = computed(() => (this.projectId() ? (this.workPick()?.newTaskTitle ?? this.context().newTaskTitle ?? '').trim() : ''));
  readonly issue = computed(() => this.issueById(this.issueId()));

  readonly projectRepos = computed(() => this.fleet.repos().filter((r) => repoBelongsToProject(r, this.projectId())));
  /** The work item's repo bindings, else the project's repos. */
  readonly candidateRepos = computed<Repo[]>(() => {
    if (!this.projectId()) return [];
    const bound = this.bindings()[this.issueId()] ?? [];
    const repos = this.fleet.repos();
    const fromBindings = bound.map((id) => repos.find((r) => r.id === id)).filter((r): r is Repo => !!r);
    return fromBindings.length > 0 ? fromBindings : this.projectRepos();
  });

  /** The context's candidates, for the skip rules (the entry point's work item or project). */
  private readonly ctxCandidateIds = computed(() => {
    const ctx = this.context();
    const bound = this.bindings()[ctx.issueId ?? ''] ?? [];
    if (bound.length > 0) return bound;
    const pid = guessProject(ctx, { issue: this.ctxIssue(), repos: this.fleet.repos(), recent: [] });
    return pid ? this.fleet.repos().filter((r) => repoBelongsToProject(r, pid)).map((r) => r.id) : [];
  });
  readonly known = computed(() => knownSteps(this.context(), this.ctxCandidateIds()));

  readonly repoIds = computed<string[]>(() => {
    const pick = this.repoPick();
    if (pick) return pick.repoIds;
    const ctx = this.context();
    if (this.fromContext() && ((ctx.repoIds?.length ?? 0) > 0 || (ctx.paths?.length ?? 0) > 0)) return ctx.repoIds ?? [];
    const cands = this.candidateRepos();
    return cands.length === 1 ? [cands[0].id] : [];
  });
  readonly paths = computed<string[]>(() => {
    const pick = this.repoPick();
    if (pick) return pick.paths;
    return this.fromContext() ? (this.context().paths ?? []) : [];
  });
  /** False once the user picked another project or work item than the context's. */
  private readonly fromContext = computed(() => {
    const ctx = this.context();
    const pick = this.projectPick();
    if (pick !== null && pick !== guessProject(ctx, { issue: this.ctxIssue(), repos: this.fleet.repos(), recent: [] })) return false;
    const work = this.workPick();
    return !work || (work.issueId === (ctx.issueId ?? '') && work.newTaskTitle === (ctx.newTaskTitle ?? ''));
  });

  readonly selectedRepos = computed(() => {
    const repos = this.fleet.repos();
    return this.repoIds()
      .map((id) => repos.find((r) => r.id === id))
      .filter((r): r is Repo => !!r);
  });

  readonly branch = computed(() => {
    const pick = this.branchPick();
    if (pick !== null) return pick;
    const ctx = this.context();
    if (ctx.branch !== undefined && this.fromContext()) return ctx.branch;
    const project = this.fleet.projects().find((p) => p.id === this.projectId());
    const settings = this.fleet.settings();
    return defaultBranch(this.issue(), this.newTaskTitle(), {
      template: project?.branch_template || settings.branch_template || '',
      user: settings.branch_user,
      projectName: project?.name,
    });
  });

  readonly workerId = computed(() => {
    const pick = this.workerPick();
    if (pick !== null) return pick;
    const ctx = this.context().workerId;
    if (ctx) return ctx;
    // Checkout locality first (SYR-WCH0N), then the session defaults.
    return machineForRepo(this.fleet.workers(), this.selectedRepos()[0], this.defaultWorkerId());
  });
  readonly worker = computed(() => this.fleet.workersById()[this.workerId()]);

  readonly views = computed(() => {
    // No checkout of the repo on the machine: open the repo step so a folder can be typed.
    const editing = this.problem() ? new Set([...this.editing(), 'repo' as const]) : this.editing();
    return stepViews({ projectId: this.projectId(), repoIds: this.repoIds(), paths: this.paths() }, this.known(), editing);
  });
  /** The work item the user chose leaves one repo: the phone skips the repo screen. */
  private readonly repoImplied = computed(() => (!!this.issueId() || !!this.newTaskTitle()) && this.candidateRepos().length === 1);
  /**
   * The phone's screens, in order; the last is always 'final'. From the steps asked,
   * without the repo a missing checkout opens: that one shows on the last screen.
   */
  readonly screens = computed(() => {
    const asked = stepViews({ projectId: this.projectId(), repoIds: this.repoIds(), paths: this.paths() }, this.known(), this.editing());
    return phoneScreens(asked, { repoImplied: this.repoImplied(), reopened: this.reopened() });
  });
  readonly screen = computed(() => phoneScreenAt(this.screens(), this.at()));
  readonly canBack = computed(() => phoneBack(this.screens(), this.screen()) !== null);

  /** Which steps show their row: every asked step on desktop, the current screen's on a phone. */
  readonly rows = computed(() => {
    const v = this.views();
    if (!this.phone()) return { project: v.project === 'row', work: v.work === 'row', repo: v.repo === 'row', branch: v.branch === 'row', where: true };
    return phoneRows(v, this.screens(), this.screen(), !!this.problem());
  });

  /** The phone's project list: recent ones first. */
  readonly phoneProjects = computed(() => {
    const recent = this.recent();
    return [...recent, ...this.projects().filter((p) => !recent.includes(p))];
  });

  readonly summary = computed(() =>
    summarySegments(this.phone() ? phoneViews(this.views(), this.screens(), this.screen(), !!this.problem()) : this.views(), {
      project: this.project(),
      issue: this.issue(),
      newTaskTitle: this.newTaskTitle(),
      repos: this.selectedRepos(),
      paths: this.paths(),
    }),
  );

  readonly workMatches = computed(() => searchWorkItems(this.issues.issues(), this.projectId(), this.workQuery(), 6));

  /** The folder the session starts in: the first repo's checkout on the machine, else the first folder, else home. */
  readonly cwd = computed(() => {
    const repo = this.selectedRepos()[0];
    const typed = this.paths()[0]?.trim() ?? '';
    if (repo) return checkoutPath(this.worker(), repo) || typed;
    return typed || '~';
  });

  readonly problem = computed(() => {
    const repo = this.selectedRepos()[0];
    if (repo && !this.cwd()) {
      const elsewhere = this.fleet
        .workers()
        .filter((w) => w.status === 'online' && !!checkoutPath(w, repo))
        .map((w) => w.name);
      const hint = elsewhere.length ? `${elsewhere.slice(0, 3).join(', ')} ${elsewhere.length === 1 ? 'has' : 'have'} one; pick it, or type its folder.` : 'Type its folder, or pick a machine that has one.';
      return `No checkout of ${repo.name} on ${this.worker()?.name || 'this machine'}. ${hint}`;
    }
    return '';
  });

  readonly whereHint = computed(() => {
    const p = this.problem();
    if (p) return p;
    const w = this.worker();
    const free = w ? diskSpace(w)?.free : undefined;
    const freeText = free ? `${Math.round(free)} GB free` : '';
    const repo = this.selectedRepos()[0];
    const local = repo && checkoutPath(this.worker(), repo);
    const parts = [local ? (this.selectedRepos().length > 1 ? `starts in ${repo.name}'s checkout` : 'checkout here') : '', freeText].filter(Boolean);
    return parts.join(' · ');
  });

  readonly selection = computed<WorkContextSelection>(() => ({
    projectId: this.projectId(),
    issueId: this.issueId() || undefined,
    newTaskTitle: this.newTaskTitle() || undefined,
    repoIds: this.repoIds(),
    paths: this.paths(),
    branch: hasRepo({ repoIds: this.repoIds(), paths: this.paths() }) ? this.branch() : '',
    worktree: this.worktree(),
    workerId: this.workerId() || undefined,
    kind: this.kind(),
    cwd: this.cwd() || '~',
    problem: this.problem(),
  }));

  constructor() {
    effect(() => {
      const sel = this.selection();
      untracked(() => this.selectionChange.emit(sel));
    });
    effect(() => {
      const ctx = this.context();
      untracked(() => {
        if (ctx.worktree === false) this.worktree.set(false);
      });
    });
    // Load the work item's repo bindings (the context's and each one picked).
    effect(() => {
      const ids = [this.context().issueId ?? '', this.issueId()].filter(Boolean);
      untracked(() => ids.forEach((id) => void this.loadIssue(id)));
    });
  }

  private issueById(id: string): Issue | null {
    if (!id) return null;
    this.fetchedTick();
    return this.issues.bySid(id) ?? this.fetched.get(id) ?? null;
  }

  private readonly loading = new Set<string>();
  private async loadIssue(id: string): Promise<void> {
    if (this.loading.has(id)) return;
    this.loading.add(id);
    try {
      const res = await this.api.getIssue(id);
      if (!res?.issue) return;
      this.fetched.set(id, res.issue);
      this.fetchedTick.update((n) => n + 1);
      const repoIds = (res.repo_bindings ?? []).map((b) => b.repo_id);
      this.bindings.update((m) => ({ ...m, [id]: repoIds, [res.issue.id]: repoIds }));
    } catch {
      // No bindings: the project's repos stand in.
    }
  }

  edit(step: WorkStep): void {
    this.editing.update((s) => new Set([...s, step]));
  }

  editAll(): void {
    this.editing.set(new Set<WorkStep>(['project', 'work', 'repo']));
  }

  /** A part of the summary line: reopen it on desktop, go back to its screen on a phone. */
  summaryTap(step: WorkStep): void {
    if (!this.phone()) {
      this.edit(step);
      return;
    }
    if (this.views()[step] === 'summary') this.edit(step);
    this.reopened.update((s) => new Set([...s, step]));
    this.moveTo(step as PhoneScreen);
  }

  next(): void {
    this.moveTo(phoneNext(this.screens(), this.screen()));
  }

  back(): void {
    const prev = phoneBack(this.screens(), this.screen());
    if (prev) this.moveTo(prev);
  }

  /** On a phone, choosing a project moves on to the next screen. */
  chooseProject(id: string): void {
    this.pickProject(id);
    if (this.phone()) this.next();
  }

  /**
   * Go to a phone screen and put focus on it (the screen, not a field: focusing a field
   * would open the on-screen keyboard over the screen's buttons).
   */
  private moveTo(screen: PhoneScreen): void {
    this.at.set(screen);
    setTimeout(() => this.host.nativeElement.querySelector<HTMLElement>('[data-wc-steps]')?.focus({ preventScroll: false }));
  }

  pickProject(id: string): void {
    if (id === this.projectId()) return;
    this.projectPick.set(id);
    this.workPick.set({ issueId: '', newTaskTitle: '' });
    this.repoPick.set(null);
    this.branchPick.set(null);
    this.workQuery.set('');
    this.repoError.set('');
    // What came after the project was for the old one: ask again.
    this.editing.update((s) => new Set([...s, 'project', 'work', 'repo']));
  }

  pickIssue(id: string): void {
    this.workPick.set({ issueId: id, newTaskTitle: '' });
    this.afterWorkChange();
    if (this.phone()) this.next();
  }

  pickNewTask(): void {
    const line = this.workQuery().trim();
    if (!line) return;
    this.workPick.set({ issueId: '', newTaskTitle: line });
    this.afterWorkChange();
    if (this.phone()) this.next();
  }

  labelOf(t: Issue): string {
    return issueLabel(t);
  }

  /** Enter in the search: the exact ref, else the only match, else a new task. */
  pickFirstWork(): void {
    const q = this.workQuery().trim().toLowerCase();
    if (!q) return;
    const matches = this.workMatches();
    const exact = matches.find((t) => issueMatchesId(t, q));
    if (exact) this.pickIssue(exact.id);
    else if (matches.length === 1) this.pickIssue(matches[0].id);
    else this.pickNewTask();
  }

  clearWork(): void {
    this.workPick.set({ issueId: '', newTaskTitle: '' });
    this.afterWorkChange();
  }

  private afterWorkChange(): void {
    this.workQuery.set('');
    this.repoPick.set(null);
    this.branchPick.set(null);
    this.editing.update((s) => new Set([...s, 'work', 'repo']));
  }

  toggleRepo(id: string): void {
    const ids = this.repoIds();
    const next = ids.includes(id) ? ids.filter((x) => x !== id) : [...ids, id];
    this.repoPick.set({ repoIds: next, paths: this.paths() });
  }

  removePath(p: string): void {
    this.repoPick.set({ repoIds: this.repoIds(), paths: this.paths().filter((x) => x !== p) });
  }

  addTyped(): void {
    const raw = this.repoDraft().trim();
    if (!raw) return;
    const typed = parseTypedRepo(raw, { repos: this.projectId() ? this.projectRepos() : [], workers: this.fleet.workers(), projectName: this.project()?.name });
    if (typed.kind === 'unknown') {
      this.repoError.set(typed.error);
      return;
    }
    if (typed.kind === 'repo') {
      const ids = this.repoIds();
      this.repoPick.set({ repoIds: ids.includes(typed.repoId) ? ids : [...ids, typed.repoId], paths: this.paths() });
    } else {
      const paths = this.paths();
      this.repoPick.set({ repoIds: this.repoIds(), paths: paths.includes(typed.path) ? paths : [...paths, typed.path] });
      if (typed.workerId) this.workerPick.set(typed.workerId);
    }
    this.repoDraft.set('');
    this.repoError.set('');
  }
}
