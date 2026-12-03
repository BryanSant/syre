import { ChangeDetectionStrategy, Component, OnInit, computed, effect, inject, input, output, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  DiscoveredRepoProposal,
  DiscoveryApplyItem,
  DiscoveryIgnoreItem,
} from '../../core/models/discovery.models';
import { FleetStore } from '../../core/state/fleet.store';
import { ProjectDiscoveryStore } from '../../core/state/project-discovery.store';
import { IconComponent } from '../../shared/icon.component';
import { ModalDialogComponent } from '../../shared/modal-dialog.component';

export interface ProposalDraftRow {
  proposal: DiscoveredRepoProposal;
  included: boolean;
  projectName: string;
  rationale: string;
}

export interface RootDraftRow {
  path: string;
  repos: number;
  selected: boolean;
  custom: boolean;
}

/**
 * Two-step workspace discovery and first-run onboarding modal (Projects Backbone Phases 3 & 4):
 * - Step 1: Confirm, add, or remove home-relative workspace roots.
 * - Step 2: Review proposed Projects (inline rename, merge multiple repos into one project,
 *   uncheck/ignore scratch repos, and optional opt-in "Smart-group with AI").
 */
@Component({
  selector: 'sy-project-onboarding-modal',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormsModule, ModalDialogComponent, IconComponent],
  template: `
    <app-modal-dialog
      labelledBy="sy-onboarding-title"
      panelClass="w-full max-w-2xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 max-h-[86vh] overflow-y-auto"
      (close)="cancel()"
    >
      <div data-dialog-header class="flex items-start gap-3 mb-4">
        <div class="flex-1">
          <div class="fs-11 font-medium text-[var(--sy-text-muted)] uppercase tracking-wide">
            Step {{ step() }} of 2
          </div>
          <h2 id="sy-onboarding-title" class="m-0 mt-0.5 fs-15 font-semibold">
            @if (step() === 1) {
              Confirm workspace folders
            } @else {
              Review discovered projects
            }
          </h2>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)]">
            @if (step() === 1) {
              {{ rootSummaryLine() }}
            } @else {
              Rename or merge repositories into the same project, or uncheck any you want Syre to ignore. Nothing is saved until you confirm.
            }
          </p>
        </div>
        <button type="button" class="sy-icon-btn" aria-label="Close" (click)="cancel()">
          <app-icon name="close" [size]="15" />
        </button>
      </div>

      @if (error()) {
        <p role="alert" class="m-0 mb-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]">
          {{ error() }}
        </p>
      }

      @if (step() === 1) {
        <div class="flex flex-col gap-3" data-testid="onboarding-step-1">
          <ul class="m-0 p-0 list-none flex flex-col gap-1.5" data-testid="workspace-roots-list">
            @for (r of roots(); track r.path) {
              <li class="flex items-center gap-2.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2">
                <input
                  type="checkbox"
                  class="accent-[var(--sy-accent)]"
                  [checked]="r.selected"
                  [attr.aria-label]="'Use workspace folder ~/' + r.path"
                  (change)="toggleRoot(r.path, $any($event.target).checked)"
                />
                <span class="font-mono-ide fs-12.5 flex-1 truncate">~/{{ r.path }}</span>
                @if (!r.custom) {
                  <span class="fs-11 text-[var(--sy-text-muted)]">
                    {{ r.repos }} {{ r.repos === 1 ? 'repo' : 'repos' }}
                  </span>
                } @else {
                  <span class="fs-11 text-[var(--sy-text-muted)]">custom</span>
                  <button
                    type="button"
                    class="sy-icon-btn sy-icon-btn-sm"
                    [attr.aria-label]="'Remove workspace folder ' + r.path"
                    (click)="removeRoot(r.path)"
                  >
                    <app-icon name="close" [size]="12" />
                  </button>
                }
              </li>
            } @empty {
              <li class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2.5 fs-12 text-[var(--sy-text-muted)]">
                No common workspace folders detected yet. Add a folder below (for example <code class="font-mono-ide">~/src</code>).
              </li>
            }
          </ul>

          <form class="flex items-center gap-2" (ngSubmit)="addCustomRoot()">
            <label class="sy-sr-only" for="sy-custom-root">Add workspace folder</label>
            <input
              id="sy-custom-root"
              name="customRoot"
              class="sy-field sy-field-sm font-mono-ide flex-1"
              placeholder="~/code or Documents/GitHub"
              [ngModel]="customRootInput()"
              (ngModelChange)="customRootInput.set($event)"
            />
            <button
              type="submit"
              class="sy-btn sy-btn-sm sy-btn-soft"
              [disabled]="!customRootInput().trim()"
              data-testid="add-workspace-root"
            >
              <app-icon name="plus" [size]="12" />
              Add folder
            </button>
          </form>

          <div class="mt-2 flex items-center justify-end gap-2">
            <button type="button" class="sy-btn sy-btn-sm" (click)="cancel()">Skip for now</button>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-primary"
              data-testid="onboarding-next"
              (click)="step.set(2)"
            >
              Next: Review projects ({{ rows().length }})
            </button>
          </div>
        </div>
      } @else {
        <div class="flex flex-col gap-3" data-testid="onboarding-step-2">
          <div class="flex flex-wrap items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-2">
            <span class="fs-12 text-[var(--sy-text-secondary)] flex-1">
              {{ includedCount() }} of {{ rows().length }} {{ rows().length === 1 ? 'repo' : 'repos' }} selected →
              <strong>{{ uniqueProjectCount() }}</strong> {{ uniqueProjectCount() === 1 ? 'project' : 'projects' }}
            </span>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              data-testid="smart-group-ai"
              [disabled]="classifying() || rows().length === 0 || busy()"
              (click)="smartGroupWithAI()"
            >
              @if (classifying()) {
                Grouping…
              } @else {
                ✦ Smart-group with AI
              }
            </button>
          </div>

          @if (aiNotice()) {
            <div
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-3 py-2 fs-11.5 text-[var(--sy-text-secondary)]"
              data-testid="ai-classify-notice"
              role="status"
            >
              {{ aiNotice() }}
            </div>
          }

          <datalist id="sy-onboarding-project-names">
            @for (name of allProjectNameSuggestions(); track name) {
              <option [value]="name"></option>
            }
          </datalist>

          <ul class="m-0 p-0 list-none flex flex-col gap-1.5" data-testid="proposals-list">
            @for (row of rows(); track row.proposal.key; let idx = $index) {
              <li
                class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-2.5 flex flex-col gap-1.5"
                [class.opacity-55]="!row.included"
                [attr.data-proposal-key]="row.proposal.key"
              >
                <div class="flex flex-wrap items-center gap-2">
                  <input
                    type="checkbox"
                    class="accent-[var(--sy-accent)]"
                    [checked]="row.included"
                    [attr.aria-label]="'Include ' + row.proposal.suggested_name"
                    (change)="setRowIncluded(idx, $any($event.target).checked)"
                  />
                  <label class="sy-sr-only" [attr.for]="'sy-prop-name-' + idx">Project name</label>
                  <input
                    [id]="'sy-prop-name-' + idx"
                    type="text"
                    list="sy-onboarding-project-names"
                    class="sy-field sy-field-sm flex-1 min-w-[160px]"
                    placeholder="Project name"
                    [disabled]="!row.included"
                    [ngModel]="row.projectName"
                    (ngModelChange)="setRowProjectName(idx, $event)"
                  />
                  @if (row.included && mergedCountFor(row.projectName) > 1) {
                    <span
                      class="rounded px-1.5 py-0.5 fs-10.5 bg-[var(--sy-raised)] text-[var(--sy-text-secondary)]"
                      data-testid="merged-project-badge"
                    >
                      Merged · {{ mergedCountFor(row.projectName) }} repos
                    </span>
                  }
                </div>
                <div class="pl-6 flex flex-col gap-0.5">
                  <div class="font-mono-ide fs-11 text-[var(--sy-text-muted)] truncate">
                    {{ row.proposal.remote_url || row.proposal.paths[0] }}
                  </div>
                  @if (row.proposal.summary) {
                    <div class="fs-11.5 text-[var(--sy-text-secondary)] truncate">{{ row.proposal.summary }}</div>
                  }
                  @if (row.rationale) {
                    <div class="fs-11 text-[var(--sy-text-muted)]" data-testid="ai-rationale">
                      ✦ {{ row.rationale }}
                    </div>
                  }
                </div>
              </li>
            } @empty {
              <li class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 py-3 fs-12 text-[var(--sy-text-muted)]">
                All discovered repositories are already registered or ignored.
              </li>
            }
          </ul>

          @if (uncheckedCount() > 0) {
            <label class="inline-flex items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]">
              <input
                type="checkbox"
                class="accent-[var(--sy-accent)]"
                [checked]="ignoreUnchecked()"
                (change)="ignoreUnchecked.set($any($event.target).checked)"
              />
              Remember {{ uncheckedCount() }} unchecked {{ uncheckedCount() === 1 ? 'repo' : 'repos' }} as ignored (don't suggest again)
            </label>
          }

          <div class="mt-2 flex items-center gap-2">
            <button type="button" class="sy-btn sy-btn-sm" (click)="step.set(1)">Back</button>
            <span class="flex-1"></span>
            <button type="button" class="sy-btn sy-btn-sm" (click)="cancel()">Cancel</button>
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-primary"
              data-testid="confirm-onboarding"
              [disabled]="busy() || (includedCount() === 0 && !(ignoreUnchecked() && uncheckedCount() > 0) && selectedRoots().length === 0)"
              (click)="confirm()"
            >
              @if (busy()) {
                Saving…
              } @else if (includedCount() > 0) {
                Confirm &amp; create ({{ uniqueProjectCount() }})
              } @else {
                Save choices
              }
            </button>
          </div>
        </div>
      }
    </app-modal-dialog>
  `,
})
export class ProjectOnboardingModalComponent implements OnInit {
  readonly initialStep = input<1 | 2>(1);
  readonly closed = output<void>();

  readonly discovery = inject(ProjectDiscoveryStore);
  private readonly fleet = inject(FleetStore);

  readonly step = signal<1 | 2>(1);
  readonly roots = signal<RootDraftRow[]>([]);
  readonly customRootInput = signal('');
  readonly rows = signal<ProposalDraftRow[]>([]);
  readonly ignoreUnchecked = signal(true);
  readonly busy = signal(false);
  readonly classifying = signal(false);
  readonly error = signal('');
  readonly aiNotice = signal('');

  private initializedFromData = false;

  readonly selectedRoots = computed(() =>
    this.roots()
      .filter((r) => r.selected)
      .map((r) => r.path),
  );

  readonly includedCount = computed(() => this.rows().filter((r) => r.included && r.projectName.trim()).length);
  readonly uncheckedCount = computed(() => this.rows().filter((r) => !r.included).length);

  readonly uniqueProjectCount = computed(() => {
    const names = new Set<string>();
    for (const r of this.rows()) {
      const n = r.projectName.trim().toLowerCase();
      if (r.included && n) names.add(n);
    }
    return names.size;
  });

  readonly allProjectNameSuggestions = computed(() => {
    const byLower = new Map<string, string>();
    for (const p of this.fleet.projects()) {
      if (!p.is_default && p.name.trim()) {
        byLower.set(p.name.trim().toLowerCase(), p.name.trim());
      }
    }
    for (const r of this.rows()) {
      const n = r.projectName.trim();
      if (n && !byLower.has(n.toLowerCase())) {
        byLower.set(n.toLowerCase(), n);
      }
    }
    return Array.from(byLower.values()).sort((a, b) => a.localeCompare(b));
  });

  readonly rootSummaryLine = computed(() => {
    const withRepos = this.roots().filter((r) => r.repos > 0);
    if (withRepos.length === 0) {
      return 'Confirm where you keep your git repositories so Syre can discover projects across your machines.';
    }
    const top = withRepos
      .slice(0, 2)
      .map((r) => `~/${r.path} (${r.repos} ${r.repos === 1 ? 'repo' : 'repos'})`)
      .join(' and ');
    return `It looks like you keep your projects in ${top}. Confirm, add, or remove folders below.`;
  });

  constructor() {
    effect(() => {
      const data = this.discovery.data();
      if (data && !this.initializedFromData) {
        this.hydrateFromDiscovery();
      }
    });
  }

  ngOnInit(): void {
    this.step.set(this.initialStep());
    if (this.discovery.data()) {
      this.hydrateFromDiscovery();
    } else {
      void this.discovery.refresh();
    }
  }

  private hydrateFromDiscovery(): void {
    const data = this.discovery.data();
    if (!data) return;
    this.initializedFromData = true;

    const seenRoots = new Set<string>();
    const draftRoots: RootDraftRow[] = [];
    for (const r of data.workspace_roots) {
      const k = r.path.toLowerCase();
      if (seenRoots.has(k)) continue;
      seenRoots.add(k);
      draftRoots.push({
        path: r.path,
        repos: r.repos,
        selected: Boolean(r.configured) || r.repos > 0,
        custom: false,
      });
    }
    for (const saved of data.saved_workspace_roots) {
      const k = saved.toLowerCase();
      if (seenRoots.has(k)) continue;
      seenRoots.add(k);
      draftRoots.push({
        path: saved,
        repos: 0,
        selected: true,
        custom: true,
      });
    }
    this.roots.set(draftRoots);

    this.rows.set(
      data.proposals.map((p) => ({
        proposal: p,
        included: true,
        projectName: p.suggested_name || p.key,
        rationale: '',
      })),
    );
  }

  toggleRoot(path: string, selected: boolean): void {
    this.roots.update((list) => list.map((r) => (r.path === path ? { ...r, selected } : r)));
  }

  removeRoot(path: string): void {
    this.roots.update((list) => list.filter((r) => r.path !== path));
  }

  addCustomRoot(): void {
    let clean = this.customRootInput().trim().replace(/\\/g, '/');
    if (clean.startsWith('~/')) clean = clean.slice(2);
    clean = clean.replace(/^\/+|\/+$/g, '');
    if (!clean) return;
    const lower = clean.toLowerCase();
    const existing = this.roots().find((r) => r.path.toLowerCase() === lower);
    if (existing) {
      this.toggleRoot(existing.path, true);
    } else {
      this.roots.update((list) => [...list, { path: clean, repos: 0, selected: true, custom: true }]);
    }
    this.customRootInput.set('');
  }

  setRowIncluded(idx: number, included: boolean): void {
    this.rows.update((list) => list.map((r, i) => (i === idx ? { ...r, included } : r)));
  }

  setRowProjectName(idx: number, projectName: string): void {
    this.rows.update((list) => list.map((r, i) => (i === idx ? { ...r, projectName } : r)));
  }

  mergedCountFor(projectName: string): number {
    const key = projectName.trim().toLowerCase();
    if (!key) return 0;
    let count = 0;
    for (const r of this.rows()) {
      if (r.included && r.projectName.trim().toLowerCase() === key) count++;
    }
    return count;
  }

  async smartGroupWithAI(): Promise<void> {
    if (this.classifying() || this.rows().length === 0) return;
    this.classifying.set(true);
    this.error.set('');
    this.aiNotice.set('');
    try {
      const proposals = this.rows().map((r) => r.proposal);
      const res = await this.discovery.classify(proposals);
      if (res.mode === 'ai' && res.groups.length > 0) {
        const assignment = new Map<string, { projectName: string; rationale: string }>();
        for (const g of res.groups) {
          for (const repo of g.repos) {
            assignment.set(repo.key, {
              projectName: g.project_name,
              rationale: g.rationale || '',
            });
          }
        }
        this.rows.update((list) =>
          list.map((row) => {
            const match = assignment.get(row.proposal.key);
            if (!match) return row;
            return {
              ...row,
              projectName: match.projectName,
              rationale: match.rationale,
            };
          }),
        );
        const modelInfo = [res.model, res.effort].filter(Boolean).join(' · ');
        this.aiNotice.set(
          modelInfo
            ? `Grouped by AI (${modelInfo}). Review the proposed names and groupings before confirming.`
            : 'Grouped by AI. Review the proposed names and groupings before confirming.',
        );
      } else {
        this.aiNotice.set(
          res.fallback_reason
            ? `AI grouping unavailable (${res.fallback_reason}) — keeping deterministic names.`
            : 'AI grouping unavailable — keeping deterministic names.',
        );
      }
    } catch (e) {
      this.aiNotice.set(
        `AI grouping failed (${e instanceof Error ? e.message : 'unavailable'}) — keeping deterministic names.`,
      );
    } finally {
      this.classifying.set(false);
    }
  }

  async confirm(): Promise<void> {
    if (this.busy()) return;
    this.busy.set(true);
    this.error.set('');
    try {
      const items: DiscoveryApplyItem[] = [];
      const ignore: DiscoveryIgnoreItem[] = [];
      const existingByLower = new Map(
        this.fleet.projects().map((p) => [p.name.trim().toLowerCase(), p]),
      );

      for (const row of this.rows()) {
        if (row.included) {
          const pName = row.projectName.trim();
          if (!pName || !row.proposal.remote_url) continue;
          const existing = existingByLower.get(pName.toLowerCase());
          items.push({
            project_id: existing?.id,
            project_name: existing ? undefined : pName,
            repo_name: row.proposal.suggested_name,
            remote_url: row.proposal.remote_url,
            default_branch: row.proposal.default_branch,
            path: row.proposal.paths[0],
          });
        } else if (this.ignoreUnchecked()) {
          ignore.push({
            key: row.proposal.key,
            remote_url: row.proposal.remote_url,
            path: row.proposal.paths[0],
          });
        }
      }

      await this.discovery.apply({
        workspace_roots: this.selectedRoots(),
        items,
        ignore,
      });
      this.discovery.closeWizard(false);
      this.closed.emit();
    } catch (e) {
      this.error.set(e instanceof Error ? e.message : 'Failed to save discovered projects');
    } finally {
      this.busy.set(false);
    }
  }

  cancel(): void {
    this.discovery.closeWizard(true);
    this.closed.emit();
  }
}
