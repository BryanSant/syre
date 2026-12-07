import { BranchTemplateInputComponent } from '../../shared/work-context/branch-template-input.component';
import { ChangeDetectionStrategy, Component, OnInit, computed, inject, output, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import { DiscoveredRepoProposal } from '../../core/models/discovery.models';
import { Project, Repo, isSharedRepo, repoBelongsToProject } from '../../core/models/syre.models';
import { DELIVERY_MODE_OPTIONS, MERGE_STYLE_OPTIONS } from '../../core/models/review.models';
import { QUESTION_AUTONOMY_OPTIONS, QuestionAutonomyLevel } from '../../core/models/question.models';
import { ApiClientService, ApiError } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { ProjectDiscoveryStore } from '../../core/state/project-discovery.store';
import { ConfirmDialogService } from '../../shared/confirm-dialog/confirm-dialog.service';
import { PipelineRunsDialogComponent } from '../pipeline/pipeline-runs-dialog.component';
import { credentialHelperCommand, deliveryChoicesFor, isHostedRepo, repoLocation } from '../githost/githost';
import { RepoGitComponent } from '../githost/repo-git.component';
import { RegistryDialogComponent } from '../registry/registry-dialog.component';
import { IconComponent } from '../../shared/icon.component';
import { ModalDialogComponent } from '../../shared/modal-dialog.component';
import { TooltipDirective } from '../../shared/tooltip.directive';

/**
 * Projects and repos: each project owns a repo registry keyed by remote_url and delivery
 * defaults. Start a chat for any registered repo from here.
 */
@Component({
  selector: 'sy-projects-dialog',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormsModule, ModalDialogComponent, IconComponent, TooltipDirective, BranchTemplateInputComponent, PipelineRunsDialogComponent, RepoGitComponent, RegistryDialogComponent],
  template: `
    <app-modal-dialog labelledBy="sy-projects-title" panelClass="w-full max-w-2xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 max-h-[86vh] overflow-y-auto" (close)="close.emit()">
      <div data-dialog-header class="flex items-start gap-3 mb-4">
        <div class="flex-1">
          <h2 id="sy-projects-title" class="m-0 fs-15 font-semibold">Projects and repos</h2>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">Organize work by project and link repositories across one or more projects.</p>
        </div>
        <button type="button" class="sy-btn sy-btn-sm" data-testid="projects-discover" (click)="openDiscoveryWizard(1)">Discover</button>
        <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="projects-new" (click)="startForm('project', '')"><app-icon name="plus" [size]="12" />Project</button>
        <button type="button" class="sy-icon-btn" aria-label="Close" (click)="close.emit()"><app-icon name="close" [size]="15" /></button>
      </div>

      @if (error()) {
        <p role="alert" class="m-0 mb-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]">{{ error() }}</p>
      }

      @if (discovery.proposals().length > 0) {
        <section class="mb-3 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] p-3" data-testid="discovered-repos-section">
          <div class="flex flex-wrap items-center gap-2 mb-2">
            <h3 class="m-0 fs-12.5 font-semibold flex-1">
              Discovered repositories ({{ discovery.proposals().length }})
            </h3>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              data-testid="projects-smart-group-ai"
              (click)="openDiscoveryWizard(2)"
            >
              ✦ Smart-group with AI
            </button>
          </div>
          <ul class="m-0 p-0 list-none flex flex-col gap-1.5">
            @for (prop of discovery.proposals(); track prop.key) {
              <li
                class="flex flex-wrap items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-2.5 py-2"
                [attr.data-discovered-key]="prop.key"
              >
                <div class="flex-1 min-w-[180px]">
                  <div class="fs-12 font-medium truncate">{{ prop.suggested_name }}</div>
                  <div class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)] truncate">{{ prop.remote_url || prop.paths[0] }}</div>
                  @if (prop.summary) {
                    <div class="fs-11 text-[var(--sy-text-secondary)] truncate">{{ prop.summary }}</div>
                  }
                </div>
                @if (nonDefaultProjects().length > 0) {
                  <select
                    class="sy-field sy-field-sm fs-11 py-0.5 max-w-[150px]"
                    [attr.aria-label]="'Target project for ' + prop.suggested_name"
                    [ngModel]="targetProjectFor(prop.key)"
                    (ngModelChange)="setTargetProject(prop.key, $event)"
                  >
                    @for (p of nonDefaultProjects(); track p.id) {
                      <option [value]="p.id">{{ p.name }}</option>
                    }
                  </select>
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    [disabled]="busy()"
                    data-testid="discovered-add-existing"
                    (click)="addDiscoveredToProject(prop)"
                  >
                    Add
                  </button>
                }
                <button
                  type="button"
                  class="sy-btn sy-btn-sm sy-btn-soft"
                  [disabled]="busy()"
                  data-testid="discovered-new-project"
                  (click)="createProjectFromDiscovered(prop)"
                >
                  New project
                </button>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  [disabled]="busy()"
                  data-testid="discovered-ignore"
                  (click)="ignoreDiscovered(prop)"
                >
                  Ignore
                </button>
              </li>
            }
          </ul>
        </section>
      }

      @if (form() === 'project') {
        <form class="mb-3 flex gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-3" (ngSubmit)="submit()">
          <label class="sy-sr-only" for="sy-proj-name">Project name</label>
          <input id="sy-proj-name" name="name" class="sy-field sy-field-sm flex-1" autofocus placeholder="Project name" [ngModel]="name()" (ngModelChange)="name.set($event)" />
          <button type="button" class="sy-btn sy-btn-sm" (click)="form.set(null)">Cancel</button>
          <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" [disabled]="!name().trim() || busy()">Add</button>
        </form>
      }

      <ul class="m-0 p-0 list-none flex flex-col gap-2" data-testid="projects-list">
        @for (p of fleet.projects(); track p.id) {
          <li class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] p-3" [attr.data-project]="p.name">
            <div class="flex items-center gap-2">
              <app-icon name="project" [size]="13" />
              <h3 class="m-0 flex-1 fs-13 font-semibold truncate">{{ p.name }}@if (p.is_default) {<span class="ml-1.5 fs-11 font-normal text-[var(--sy-text-muted)]">built-in</span>}</h3>
              <button type="button" class="sy-btn sy-btn-sm" [attr.data-testid]="'project-registry-' + p.sid" (click)="registryOf.set(p)" [attr.aria-label]="'Container images of ' + p.name" syTooltip="The project's images in the hub's registry">Images</button>
              <button type="button" class="sy-btn sy-btn-sm" (click)="startForm('repo', p.id)" [attr.aria-label]="'Add a repo to ' + p.name"><app-icon name="plus" [size]="12" />Repo</button>
              @if (!p.is_default) {
                <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Delete project ' + p.name" syTooltip="Delete the project (shared repos stay in other projects)" (click)="deleteProject(p)"><app-icon name="trash" [size]="13" /></button>
              }
            </div>
            @if (p.headline) {
              <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">{{ p.headline }} <span class="text-[var(--sy-text-muted)]" aria-hidden="true">✦</span><span class="sy-sr-only">(written by the orchestrator)</span></p>
            }
            <div class="mt-2 flex flex-wrap items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
              <span>Delivery:</span>
              <select class="sy-field sy-field-sm fs-11 py-0.5" [attr.aria-label]="'Delivery mode for project ' + p.name" [ngModel]="p.delivery_mode || ''" (ngModelChange)="updateProjectDelivery(p, $event, p.merge_style || '')">
                <option value="">Inherit global</option>
                @for (opt of deliveryModeChoices; track opt.value) {
                  <option [value]="opt.value">{{ opt.label }}</option>
                }
              </select>
              <select class="sy-field sy-field-sm fs-11 py-0.5" [attr.aria-label]="'Merge style for project ' + p.name" [ngModel]="p.merge_style || ''" (ngModelChange)="updateProjectDelivery(p, p.delivery_mode || '', $event)">
                <option value="">Inherit style</option>
                @for (opt of mergeStyleChoices; track opt.value) {
                  <option [value]="opt.value">{{ opt.label }}</option>
                }
              </select>
              <span>Questions:</span>
              <select
                class="sy-field sy-field-sm fs-11 py-0.5"
                [attr.aria-label]="'Question autonomy for project ' + p.name"
                [attr.data-testid]="'project-question-autonomy-' + p.sid"
                [ngModel]="p.autonomy?.question_autonomy || ''"
                (ngModelChange)="updateProjectQuestionAutonomy(p, $event)"
              >
                <option value="">Inherit global</option>
                @for (opt of questionAutonomyChoices; track opt.value) {
                  <option [value]="opt.value">{{ opt.shortLabel }}</option>
                }
              </select>
              <label class="inline-flex items-center gap-1" title="At most this many of the project's tasks and issue runs at once; more wait in the queue. Empty: no limit.">
                <span>At once:</span>
                <input
                  type="number"
                  min="0"
                  max="1000"
                  class="sy-field sy-field-sm fs-11 py-0.5 w-16"
                  placeholder="any"
                  [attr.aria-label]="'Most at once for project ' + p.name"
                  [attr.data-testid]="'project-max-concurrent-' + p.sid"
                  [value]="p.max_concurrent || ''"
                  (change)="updateProjectCap(p, $any($event.target).value)"
                />
              </label>
              <label class="inline-flex items-center gap-1" title="Run this project's agent sessions in a container (Linux machines with Podman or Docker): an image such as fedora:45, or a Containerfile or Dockerfile path in the repo. The host's agent and its login are mounted in. Empty: off.">
                <span>Container:</span>
                <input
                  type="text"
                  class="sy-field sy-field-sm text-[11px] py-0.5 w-40"
                  placeholder="off"
                  [attr.aria-label]="'Container image or Containerfile for project ' + p.name"
                  [attr.data-testid]="'project-container-' + p.sid"
                  [value]="p.containerfile || p.container_image || ''"
                  (change)="updateProjectContainer(p, $any($event.target).value)"
                />
              </label>
              <div class="basis-full" title="The branch Syre suggests for this project's work, and the one Autopilot works on (SYR-3XZER). Empty: the fleet's, from Settings.">
                <span class="block mb-0.5">Branch names:</span>
                <sy-branch-template-input
                  [testId]="'project-branch-template-' + p.sid"
                  [label]="'Branch name template for project ' + p.name"
                  [placeholder]="fleetBranchTemplate() || '{type}/{ref}-{slug}'"
                  [value]="p.branch_template || ''"
                  [user]="fleet.settings().branch_user || ''"
                  [projectName]="p.name"
                  (valueChange)="updateProjectBranchTemplate(p, $event)"
                />
              </div>
            </div>
            @if (form() === 'repo' && parentId() === p.id) {
              <form class="mt-2 grid grid-cols-[minmax(0,2fr)_minmax(0,1fr)] gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-3" (ngSubmit)="submit()">
                @if (attachableRepos(p.id).length > 0) {
                  <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)] col-span-2">Attach existing repo
                    <select name="attach_repo_id" class="sy-field sy-field-sm" [attr.data-testid]="'attach-repo-select-' + p.sid" [ngModel]="attachRepoId()" (ngModelChange)="attachRepoId.set($event)">
                      <option value="">Register a new repository URL…</option>
                      @for (existing of attachableRepos(p.id); track existing.id) {
                        <option [value]="existing.id">{{ existing.name }} ({{ location(existing) }})</option>
                      }
                    </select>
                  </label>
                }
                @if (!attachRepoId()) {
                  <label class="col-span-2 flex items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
                    <input type="checkbox" name="hosted" data-testid="repo-hosted-toggle" [ngModel]="hosted()" (ngModelChange)="hosted.set($event)" />
                    Hosted by Syre: the hub keeps the repo, with no other remote
                  </label>
                  @if (hosted()) {
                    <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)] col-span-2">Import from (optional)
                      <input name="import_url" class="sy-field sy-field-sm font-mono-ide" placeholder="A repository URL or a path on the hub; empty starts empty" [ngModel]="importUrl()" (ngModelChange)="importUrl.set($event)" />
                    </label>
                  } @else {
                    <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)] col-span-2">Remote URL
                      <input name="remote_url" class="sy-field sy-field-sm font-mono-ide" autofocus placeholder="https://github.com/org/repo.git" [ngModel]="remoteUrl()" (ngModelChange)="remoteUrl.set($event)" />
                    </label>
                  }
                  <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)]">{{ hosted() ? 'Name' : 'Name (optional)' }}
                    <input name="name" class="sy-field sy-field-sm" [placeholder]="hosted() ? 'Letters, digits, . _ -' : 'Defaults to repo name'" [ngModel]="name()" (ngModelChange)="name.set($event)" />
                  </label>
                  <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)]">Default branch (optional)
                    <input name="default_branch" class="sy-field sy-field-sm font-mono-ide" placeholder="main" [ngModel]="defaultBranch()" (ngModelChange)="defaultBranch.set($event)" />
                  </label>
                }
                <div class="col-span-2 flex justify-end gap-2">
                  <button type="button" class="sy-btn sy-btn-sm" (click)="form.set(null)">Cancel</button>
                  <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" [disabled]="!canSubmitRepo() || busy()">{{ attachRepoId() ? 'Attach repo' : 'Add repo' }}</button>
                </div>
              </form>
            }
            <ul class="m-0 mt-2 p-0 list-none flex flex-col gap-0.5">
              @for (r of reposOf(p.id); track r.id) {
                <li>
                  <div class="group flex items-center gap-2 rounded-[var(--sy-radius-md)] px-2 py-1 hover:bg-[var(--sy-raised)]">
                    <app-icon name="repo" [size]="12" />
                    <span class="fs-12.5 truncate">{{ r.name }}</span>
                    @if (isShared(r)) {
                      <span class="rounded px-1.5 py-0.5 fs-10 bg-[var(--sy-raised)] text-[var(--sy-text-muted)]" data-testid="repo-shared-badge" [syTooltip]="'Shared across ' + sharedCount(r) + ' projects'">shared</span>
                    }
                    @if (isHosted(r)) {
                      <span class="rounded px-1.5 py-0.5 fs-10 bg-[var(--sy-raised)] text-[var(--sy-text-muted)]" [attr.data-testid]="'repo-hosted-badge-' + r.sid" syTooltip="Hosted by Syre: clone it from the hub">hosted</span>
                    }
                    <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] truncate" [attr.data-testid]="'repo-location-' + r.sid">{{ location(r) }}</span>
                    @if (r.default_branch) {
                      <span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)]">({{ r.default_branch }})</span>
                    }
                    <span class="flex-1"></span>
                    <button type="button" class="sy-btn sy-btn-sm" [attr.data-testid]="'repo-pipeline-runs-' + r.sid" (click)="runsOf.set({ project: p, repo: r })" [attr.aria-label]="'Pipeline runs of ' + r.name">Runs</button>
                    <button type="button" class="sy-btn sy-btn-sm" (click)="startChat(p, r)" [attr.aria-label]="'Start a chat in ' + r.name">Chat here</button>
                    <button type="button" class="sy-icon-btn sy-icon-btn-sm" [attr.aria-label]="'Remove repo ' + r.name" [syTooltip]="isShared(r) ? 'Detach from this project (kept in other projects)' : 'Remove the repo from the project'" (click)="deleteRepo(p, r)"><app-icon name="close" [size]="12" /></button>
                  </div>
                  <div class="ml-5 mb-1 flex flex-wrap items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
                    <select class="sy-field sy-field-sm fs-11 py-0.5" [attr.aria-label]="'Delivery mode for repo ' + r.name" [ngModel]="r.delivery_mode || ''" (ngModelChange)="updateRepoDelivery(p, r, $event, r.merge_style || '')">
                      <option value="">{{ isHosted(r) ? 'Inherit project (direct if it opens PRs)' : 'Inherit project' }}</option>
                      @for (opt of repoDeliveryChoices(r); track opt.value) {
                        <option [value]="opt.value">{{ opt.label }}</option>
                      }
                    </select>
                    <select class="sy-field sy-field-sm fs-11 py-0.5" [attr.aria-label]="'Merge style for repo ' + r.name" [ngModel]="r.merge_style || ''" (ngModelChange)="updateRepoDelivery(p, r, r.delivery_mode || '', $event)">
                      <option value="">Inherit style</option>
                      @for (opt of mergeStyleChoices; track opt.value) {
                        <option [value]="opt.value">{{ opt.label }}</option>
                      }
                    </select>
                  </div>
                  @if (isHosted(r) && r.clone_url) {
                    <p class="ml-5 mb-1 mt-0 fs-11 text-[var(--sy-text-muted)]" [attr.data-testid]="'repo-clone-help-' + r.sid">
                      Clone: <span class="font-mono-ide select-all">git clone {{ r.clone_url }}</span>. Sign git in with your Syre login once:
                      <span class="font-mono-ide select-all">{{ helperCommand(r) }}</span>
                    </p>
                  }
                  @if (isHosted(r)) {
                    <sy-repo-git class="block ml-5 mb-1" [repo]="r" />
                  }
                  <details class="ml-5 mb-1 fs-11 text-[var(--sy-text-muted)]" [attr.data-testid]="'repo-pipeline-' + r.sid" [open]="!!r.pipeline">
                    <summary class="cursor-pointer">Pipeline: {{ r.pipeline ? 'stored in Syre' : 'the repo’s .syre/pipeline.toml' }}</summary>
                    <p class="m-0 mt-1">
                      For a repo that cannot carry <span class="font-mono-ide">.syre/pipeline.toml</span> (someone else’s repo), store the same TOML here. When set, it is the repo’s pipeline and the file is not read. Leave it empty to use the file.
                    </p>
                    <label class="sy-sr-only" [attr.for]="'sy-repo-pipeline-' + r.sid">Pipeline for repo {{ r.name }}</label>
                    <textarea
                      [id]="'sy-repo-pipeline-' + r.sid"
                      class="sy-field sy-field-sm font-mono-ide fs-11 mt-1 w-full"
                      rows="7"
                      spellcheck="false"
                      [attr.data-testid]="'repo-pipeline-text-' + r.sid"
                      [placeholder]="pipelinePlaceholder"
                      [value]="pipelineDraft(r)"
                      (input)="setPipelineDraft(r, $any($event.target).value)"
                    ></textarea>
                    <div class="mt-1 flex justify-end gap-2">
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        [attr.data-testid]="'repo-pipeline-save-' + r.sid"
                        [disabled]="busy() || !pipelineDirty(r)"
                        (click)="saveRepoPipeline(p, r)"
                      >
                        Save pipeline
                      </button>
                    </div>
                  </details>
                </li>
              } @empty {
                <li class="px-2 fs-12 text-[var(--sy-text-muted)]">No repos yet.</li>
              }
            </ul>
          </li>
        } @empty {
          <li class="fs-12.5 text-[var(--sy-text-muted)]">No projects yet.</li>
        }
      </ul>

      @if (discovery.ignored().length > 0) {
        <details class="mt-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2" data-testid="ignored-repos-section">
          <summary class="cursor-pointer fs-12 text-[var(--sy-text-secondary)]">
            Ignored repositories ({{ discovery.ignored().length }})
          </summary>
          <ul class="m-0 mt-2 p-0 list-none flex flex-col gap-1">
            @for (ig of discovery.ignored(); track ig.key) {
              <li class="flex items-center gap-2 fs-11.5 text-[var(--sy-text-muted)]">
                <span class="font-mono-ide flex-1 truncate">{{ ig.remote_url || ig.key }}</span>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm"
                  [disabled]="busy()"
                  data-testid="unignore-repo"
                  (click)="unignoreRepo(ig.key)"
                >
                  Restore
                </button>
              </li>
            }
          </ul>
        </details>
      }
    </app-modal-dialog>
    @if (runsOf(); as o) {
      <sy-pipeline-runs-dialog [project]="o.project" [repo]="o.repo" (close)="runsOf.set(null)" />
    }
    @if (registryOf(); as p) {
      <sy-registry-dialog [project]="p" (close)="registryOf.set(null)" />
    }
  `,
})
export class ProjectsDialogComponent implements OnInit {
  readonly close = output<void>();
  /** Start a chat for a registered repo (the caller opens the session dialog). */
  readonly chat = output<{ repo: Repo; projectId?: string }>();
  readonly fleet = inject(FleetStore);
  readonly discovery = inject(ProjectDiscoveryStore);
  private readonly api = inject(ApiClientService);
  private readonly confirmDialog = inject(ConfirmDialogService);

  readonly form = signal<'project' | 'repo' | null>(null);
  readonly parentId = signal('');
  readonly name = signal('');
  readonly remoteUrl = signal('');
  readonly defaultBranch = signal('');
  readonly attachRepoId = signal('');
  /** The new repo is hosted by Syre (no remote URL; optionally imported). */
  readonly hosted = signal(false);
  readonly importUrl = signal('');
  readonly busy = signal(false);
  readonly error = signal('');
  /** The repo whose pipeline runs are open (over this dialog). */
  readonly runsOf = signal<{ project: Project; repo: Repo } | null>(null);
  /** The project whose registry images are open (over this dialog). */
  readonly registryOf = signal<Project | null>(null);
  readonly deliveryModeChoices = DELIVERY_MODE_OPTIONS.filter((o) => o.value !== '');
  readonly mergeStyleChoices = MERGE_STYLE_OPTIONS;
  readonly questionAutonomyChoices = QUESTION_AUTONOMY_OPTIONS;
  private readonly selectedTargets = signal<Record<string, string>>({});

  readonly nonDefaultProjects = computed(() => this.fleet.projects().filter((p) => !p.is_default));

  ngOnInit(): void {
    void this.discovery.refresh();
  }

  openDiscoveryWizard(step: 1 | 2): void {
    this.close.emit();
    this.discovery.openWizard(step);
  }

  targetProjectFor(key: string): string {
    const picked = this.selectedTargets()[key];
    if (picked && this.nonDefaultProjects().some((p) => p.id === picked)) return picked;
    return this.nonDefaultProjects()[0]?.id ?? '';
  }

  setTargetProject(key: string, projectId: string): void {
    this.selectedTargets.update((cur) => ({ ...cur, [key]: projectId }));
  }

  async addDiscoveredToProject(prop: DiscoveredRepoProposal): Promise<void> {
    const projectId = this.targetProjectFor(prop.key);
    if (!projectId || !prop.remote_url) return;
    await this.run(async () => {
      await this.discovery.apply({
        items: [
          {
            project_id: projectId,
            repo_name: prop.suggested_name,
            remote_url: prop.remote_url,
            default_branch: prop.default_branch,
            path: prop.paths[0],
          },
        ],
      });
    });
  }

  async createProjectFromDiscovered(prop: DiscoveredRepoProposal): Promise<void> {
    if (!prop.remote_url) return;
    await this.run(async () => {
      await this.discovery.apply({
        items: [
          {
            project_name: prop.suggested_name || prop.key,
            repo_name: prop.suggested_name,
            remote_url: prop.remote_url,
            default_branch: prop.default_branch,
            path: prop.paths[0],
          },
        ],
      });
    }, prop.suggested_name);
  }

  async ignoreDiscovered(prop: DiscoveredRepoProposal): Promise<void> {
    await this.run(async () => {
      await this.discovery.ignoreRepo({
        key: prop.key,
        remote_url: prop.remote_url,
        path: prop.paths[0],
      });
    });
  }

  async unignoreRepo(key: string): Promise<void> {
    await this.run(async () => {
      await this.discovery.unignoreRepo(key);
    });
  }

  reposOf(projectId: string): Repo[] {
    return this.fleet.repos().filter((r) => repoBelongsToProject(r, projectId));
  }

  attachableRepos(projectId: string): Repo[] {
    return this.fleet.repos().filter((r) => !repoBelongsToProject(r, projectId));
  }

  isHosted(r: Repo): boolean {
    return isHostedRepo(r);
  }

  location(r: Repo): string {
    return repoLocation(r);
  }

  repoDeliveryChoices(r: Repo): ReadonlyArray<{ value: string; label: string }> {
    return deliveryChoicesFor(r);
  }

  helperCommand(r: Repo): string {
    return credentialHelperCommand(r.clone_url ?? '');
  }

  canSubmitRepo(): boolean {
    if (this.attachRepoId()) return true;
    return this.hosted() ? !!this.name().trim() : !!this.remoteUrl().trim();
  }

  isShared(r: Repo): boolean {
    return isSharedRepo(r);
  }

  sharedCount(r: Repo): number {
    return r.project_ids.length;
  }

  startForm(kind: 'project' | 'repo', parent: string): void {
    this.error.set('');
    if (this.form() === kind && this.parentId() === parent) {
      this.form.set(null);
      return;
    }
    this.form.set(kind);
    this.parentId.set(parent);
    this.name.set('');
    this.remoteUrl.set('');
    this.defaultBranch.set('');
    this.attachRepoId.set('');
    this.hosted.set(false);
    this.importUrl.set('');
  }

  async submit(): Promise<void> {
    const kind = this.form();
    if (!kind || this.busy()) return;
    this.busy.set(true);
    this.error.set('');
    try {
      const name = this.name().trim();
      if (kind === 'project') {
        this.fleet.upsertProject(await this.api.createProject({ name }));
      } else if (this.attachRepoId()) {
        this.fleet.upsertRepo(await this.api.createRepo(this.parentId(), { repo_id: this.attachRepoId() }));
      } else if (this.hosted()) {
        this.fleet.upsertRepo(
          await this.api.createRepo(this.parentId(), {
            hosted: true,
            name,
            default_branch: this.defaultBranch().trim() || undefined,
            import_url: this.importUrl().trim() || undefined,
          }),
        );
      } else {
        this.fleet.upsertRepo(
          await this.api.createRepo(this.parentId(), {
            remote_url: this.remoteUrl().trim(),
            name: name || undefined,
            default_branch: this.defaultBranch().trim() || undefined,
          }),
        );
      }
      this.form.set(null);
    } catch (err) {
      this.error.set(formatProjectError(err, 'Could not save', kind === 'project' ? this.name().trim() : undefined));
    } finally {
      this.busy.set(false);
    }
  }

  async deleteProject(p: Project): Promise<void> {
    if (p.is_default) return;
    const confirmed = await this.confirmDialog.confirm({
      title: 'Delete project?',
      message: `Delete project “${p.name}”? Shared repos remain in their other projects.`,
      confirmLabel: 'Delete project',
      danger: true,
    });
    if (!confirmed) return;
    await this.run(async () => {
      await this.api.deleteProject(p.id);
      this.fleet.removeProject(p.id);
    });
  }

  async updateProjectDelivery(p: Project, delivery_mode: string, merge_style: string): Promise<void> {
    await this.run(async () => {
      this.fleet.upsertProject(await this.api.updateProject(p.id, { delivery_mode, merge_style }));
    });
  }

  async updateProjectQuestionAutonomy(p: Project, raw: string): Promise<void> {
    const question_autonomy = (raw || '') as '' | QuestionAutonomyLevel;
    await this.run(async () => {
      this.fleet.upsertProject(
        await this.api.updateProject(p.id, { autonomy: { ...(p.autonomy ?? {}), question_autonomy } }),
      );
    });
  }

  /** At most this many of the project's work at once; empty or 0 lifts the cap (SYR-WZGZ6). */
  async updateProjectCap(p: Project, raw: string): Promise<void> {
    const n = raw.trim() === '' ? 0 : Number(raw);
    if (!Number.isInteger(n) || n < 0) return;
    await this.run(async () => {
      this.fleet.upsertProject(await this.api.updateProject(p.id, { max_concurrent: n }));
    });
  }

  /**
   * hermetic_container (SYR-4HJ5Q): a path ending in Containerfile or Dockerfile is built
   * from the repo; anything else is an image reference. Empty turns it off.
   */
  async updateProjectContainer(p: Project, raw: string): Promise<void> {
    const v = raw.trim();
    const isFile = /(^|\/)(Containerfile|Dockerfile)([.\w-]*)$/i.test(v);
    await this.run(async () => {
      this.fleet.upsertProject(
        await this.api.updateProject(p.id, { container_image: isFile ? '' : v, containerfile: isFile ? v : '' }),
      );
    });
  }

  /** The fleet's branch template: a project without its own uses it. */
  fleetBranchTemplate(): string {
    return this.fleet.settings().branch_template || '';
  }

  async updateProjectBranchTemplate(p: Project, v: string): Promise<void> {
    await this.run(async () => {
      this.fleet.upsertProject(await this.api.updateProject(p.id, { branch_template: v }));
    });
  }

  async updateRepoDelivery(p: Project, r: Repo, delivery_mode: string, merge_style: string): Promise<void> {
    await this.run(async () => {
      this.fleet.upsertRepo(await this.api.updateRepo(p.id, r.id, { delivery_mode, merge_style }));
    });
  }

  readonly pipelinePlaceholder = PIPELINE_PLACEHOLDER;
  /** Unsaved pipeline edits by repo id. */
  private readonly pipelineDrafts = signal<Record<string, string>>({});

  pipelineDraft(r: Repo): string {
    return this.pipelineDrafts()[r.id] ?? r.pipeline ?? '';
  }

  setPipelineDraft(r: Repo, text: string): void {
    this.pipelineDrafts.update((cur) => ({ ...cur, [r.id]: text }));
  }

  pipelineDirty(r: Repo): boolean {
    const draft = this.pipelineDrafts()[r.id];
    return draft !== undefined && draft !== (r.pipeline ?? '');
  }

  /** Stores the repo's pipeline in Syre (the hub checks it with the gate's parser); empty clears it. */
  async saveRepoPipeline(p: Project, r: Repo): Promise<void> {
    const pipeline = this.pipelineDraft(r);
    await this.run(async () => {
      this.fleet.upsertRepo(await this.api.updateRepo(p.id, r.id, { pipeline }));
      this.pipelineDrafts.update((cur) => {
        const next = { ...cur };
        delete next[r.id];
        return next;
      });
    });
  }

  async deleteRepo(p: Project, r: Repo): Promise<void> {
    await this.run(async () => {
      const res = await this.api.deleteRepo(p.id, r.id);
      if (res.deleted === false && res.repo) {
        this.fleet.upsertRepo(res.repo);
      } else {
        this.fleet.removeRepo(r.id);
      }
    });
  }

  startChat(p: Project, repo: Repo): void {
    this.chat.emit({ repo, projectId: p.id });
  }

  private async run(fn: () => Promise<void>, conflictName?: string): Promise<void> {
    this.error.set('');
    try {
      await fn();
    } catch (err) {
      this.error.set(formatProjectError(err, 'Could not save changes', conflictName));
    }
  }
}

/** An example hub-stored pipeline (the .syre/pipeline.toml format). */
export const PIPELINE_PLACEHOLDER = '[[step]]\nname = "test"\nrun = "go test ./..."';

/** Formats project/repo API errors, turning 409 duplicate-name conflicts into clear messages. */
export function formatProjectError(err: unknown, fallback: string, conflictName?: string): string {
  if (err instanceof ApiError && err.status === 409) {
    const cleaned = err.message.replace(/^duplicate(?:\s+record)?:\s*/i, '').trim();
    if (cleaned && !/^HTTP\s+409$/i.test(cleaned)) {
      return cleaned.charAt(0).toUpperCase() + cleaned.slice(1);
    }
    return conflictName ? `A project named "${conflictName}" already exists.` : 'A project with that name already exists.';
  }
  return err instanceof Error && err.message ? err.message : fallback;
}
