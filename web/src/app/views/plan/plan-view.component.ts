import { DOCUMENT } from '@angular/common';
import { routeSid } from '../../core/routing/sid-links';
import { ChangeDetectionStrategy, Component, DestroyRef, ElementRef, afterNextRender, computed, effect, inject, signal, untracked, viewChild } from '@angular/core';
import { toSignal } from '@angular/core/rxjs-interop';
import { ActivatedRoute, Router } from '@angular/router';
import { map } from 'rxjs';
import { WorkColumn } from '../../core/state/work-logic';
import { WorkStore } from '../../core/state/work.store';
import { DecisionsStore } from '../../core/state/decisions.store';
import { FleetStore } from '../../core/state/fleet.store';
import { ProjectDiscoveryStore } from '../../core/state/project-discovery.store';
import { IssueStore } from '../../core/state/issue.store';
import { IconComponent } from '../../shared/icon.component';
import { SyFlipGroupDirective } from '../../shared/motion/flip-group.directive';
import { ControlLabelComponent } from '../control-label.component';
import { MIN_MAIN_WIDTH, VIEW_PANELS, ViewUiStore, fitSidePanels } from '../view-ui.store';
import { PaneSashComponent } from '../pane-sash.component';
import { EntryContext, boardContext } from '../session-entry';
import { isPhoneWidth } from '../../app.routes';
import { ReviewPanelComponent } from './review-panel.component';
import { AutopilotControlComponent } from './autopilot-control.component';
import { ItemSpinnerComponent } from '../item-spinner.component';
import { IssuePanelComponent } from './issue-panel.component';
import { NewIssueDialogComponent } from './new-issue-dialog.component';
import { BoardCard, BoardColumn, SwimlaneBy, buildIssueBoard, defaultLaneBy } from './board-logic';
import { DisplayIdPipe } from '../../shared/display-id.pipe';
import { IssueIdComponent } from '../../shared/issue-id.component';
import { isApplePlatform, shortcutLabel } from '../../layout/hotkey.service';
import { StallStore } from '../../core/state/stall.store';

export const COLUMN_LABELS: Record<BoardColumn, string> = {
  backlog: 'Backlog',
  queued: 'Queued',
  running: 'Running',
  awaiting_decision: 'Awaiting decision',
  review: 'Review',
  done: 'Done',
};

const VIEW_KEY = 'syre.plan.view';
const LANE_KEY = 'syre.plan.lanes';

/**
 * 2 Plan: the flow board. Columns follow issue status. Swimlanes are Expedite plus
 * one per epic, initiative or project. Ad-hoc tasks and chats with no issue stay
 * on the board. ⌘B toggles board and list; a phone opens on the list.
 */
@Component({
  selector: 'sy-plan-view',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [DisplayIdPipe, IssueIdComponent, ItemSpinnerComponent, IconComponent, ControlLabelComponent, ReviewPanelComponent, AutopilotControlComponent, IssuePanelComponent, NewIssueDialogComponent, PaneSashComponent, SyFlipGroupDirective],
  host: { class: 'flex flex-col h-full min-h-0' },
  template: `
    <div class="flex flex-wrap items-center gap-3 px-4 pt-3 pb-2 fs-12.5 shrink-0">
      <label class="inline-flex items-center gap-1.5 text-[var(--sy-text-muted)]">Lanes
        <select class="sy-field sy-field-sm" data-testid="lane-by" aria-label="Swimlanes" [value]="laneBy()" (change)="setLane($any($event.target).value)">
          <option value="epic">Epic</option>
          <option value="initiative">Initiative</option>
          <option value="project">Project</option>
        </select>
      </label>
      <div class="inline-flex rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-0.5" role="group" aria-label="View">
        <button type="button" class="sy-btn sy-btn-sm" [attr.aria-pressed]="view() === 'board'" data-testid="view-board" (click)="setView('board')">Board</button>
        <button type="button" class="sy-btn sy-btn-sm" [attr.aria-pressed]="view() === 'list'" data-testid="view-list" (click)="setView('list')">List</button>
      </div>
      <span class="sy-kbd" aria-hidden="true">{{ toggleViewShortcut }}</span>
      <button type="button" class="sy-btn sy-btn-sm" [attr.aria-pressed]="showBacklog()" data-testid="show-backlog" (click)="showBacklog.set(!showBacklog())">Backlog</button>
      <button type="button" class="sy-btn sy-btn-sm" [attr.aria-pressed]="showClosed()" data-testid="show-closed" (click)="showClosed.set(!showClosed())">Failed &amp; canceled</button>
      <sy-autopilot-control />
      <span class="ml-auto hidden xl:inline text-[var(--sy-text-secondary)]">Syre moves the cards; you review and decide.</span>
      <button type="button" class="sy-btn sy-btn-sm" data-testid="open-projects" (click)="ui.projectsOpen.set(true)">
        <app-icon name="project" [size]="12" />
        Projects
      </button>
      <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="new-issue" (click)="creating.set(true)">
        <app-icon name="plus" [size]="12" />
        New issue
      </button>
      <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="new-task" (click)="ui.newSession('chat', null, newTaskContext())">
        <app-icon name="plus" [size]="12" />
        New task
      </button>
    </div>

    @if (missingSid()) {
      <div class="mx-4 mb-2 flex flex-wrap items-center justify-between gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-3 py-2 fs-12.5 text-[var(--sy-text-secondary)] shrink-0" role="status" data-testid="work-not-found">
        <span>No work item {{ missingSid() | displayId }} here (it may have been removed).</span>
        <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" (click)="clear()">Clear</button>
      </div>
    }

    @if (discovery.proposals().length > 0 && !discovery.onboardingRecommended() && !discovery.dismissedBanner()) {
      <div
        class="mx-4 mb-2 flex flex-wrap items-center justify-between gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] px-3 py-2 fs-12 text-[var(--sy-text-secondary)] shrink-0"
        role="status"
        data-testid="work-discovery-banner"
      >
        <span>
          Found {{ discovery.proposals().length }} new {{ discovery.proposals().length === 1 ? 'repository' : 'repositories' }} in your workspace ({{ discoveryPreviewNames() }}).
        </span>
        <div class="flex items-center gap-1.5">
          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" (click)="discovery.openWizard(2)">Review &amp; add</button>
          <button type="button" class="sy-btn sy-btn-sm" (click)="discovery.dismissBanner()">Dismiss</button>
        </div>
      </div>
    }

    <div #splitRow class="flex flex-1 min-h-0">
      <main class="flex-1 min-w-0 overflow-auto px-4 pb-4" aria-label="Work board">
        @if (view() === 'board') {
          <div class="sy-board" role="table" aria-label="Work by lane and state" data-testid="work-board" [style.--board-cols]="board().columns.length" syFlipGroup [syFlipTrigger]="board()" [syFlipReset]="laneBy()">
            <div role="row" class="contents">
              <div role="columnheader" class="sy-board-head"><span class="sy-sr-only">Lane</span></div>
              @for (c of board().columns; track c) {
                <div role="columnheader" class="sy-board-head" [attr.data-column]="c" [class.text-[var(--sy-amber)]]="c === 'awaiting_decision' && countOf(c) > 0">
                  {{ labels[c] }}
                  <span class="font-mono-ide normal-case tracking-normal" [attr.data-testid]="'count-' + c">{{ countOf(c) }}</span>
                </div>
              }
            </div>
            @for (lane of board().lanes; track lane.key) {
              <div role="row" class="contents" [attr.data-lane]="lane.name">
                <div role="rowheader" class="pt-2.5 fs-12.5 font-medium" [class.text-[var(--sy-amber)]]="lane.expedite" [class.text-[var(--sy-text)]]="!lane.expedite">
                  <div class="truncate">{{ lane.expedite ? '⚑ Expedite' : lane.name }}</div>
                  @if (lane.rollup; as roll) {
                    <div class="mt-0.5 fs-10.5 font-normal text-[var(--sy-text-muted)]" data-testid="lane-rollup">{{ roll.done }}/{{ roll.total }} · {{ roll.running }} running · {{ roll.blocked }} blocked</div>
                  }
                </div>
                @for (c of board().columns; track c) {
                  <div role="cell" class="pt-1.5 min-h-[44px] flex flex-col gap-1.5" [attr.data-cell]="c">
                    @for (card of lane.cells[c]; track card.id) {
                      <button
                        type="button"
                        class="sy-work-card"
                        [class.sy-work-card-selected]="isSelected(card)"
                        [class.sy-work-card-blocked]="card.blocked"
                        [attr.aria-current]="isSelected(card) ? 'true' : null"
                        [attr.data-card]="card.sid"
                        [attr.data-flip-id]="card.id"
                        [attr.data-blocked]="card.blocked ? 'true' : null"
                        (click)="selectCard(card)"
                      >
                        <span class="flex items-center gap-1.5 w-full">
                          @if (card.work) {
                            <sy-item-spinner [item]="card.work" [size]="20" [wordless]="true" class="shrink-0" />
                          }
                          <sy-issue-id class="fs-10.5 text-[var(--sy-text-muted)]" [label]="card.label" [note]="card.labelNote" data-testid="card-label" />
                          @if (card.priority) {
                            <span class="fs-10 font-semibold text-[var(--sy-text-secondary)]" [class.text-[var(--sy-amber)]]="card.priority === 'P0'">{{ card.priority }}</span>
                          }
                          <span class="flex-1"></span>
                          @if (card.work) {
                            <sy-control-label [label]="card.work.control" />
                          }
                          @if (card.acceptanceTotal > 0) {
                            <span class="font-mono-ide fs-10.5 text-[var(--sy-text-muted)]" data-testid="acceptance-progress">{{ card.acceptanceDone }}/{{ card.acceptanceTotal }}</span>
                          }
                        </span>
                        <span class="block mt-1 fs-12.5 text-[var(--sy-text)] line-clamp-2">{{ card.title }}</span>
                        @if (card.kind === 'issue') {
                          @if (card.waiting) {
                            <span class="block mt-0.5 fs-11 text-[var(--sy-amber)]" data-testid="card-waiting">Waiting for you</span>
                          } @else if (card.stall) {
                            <span class="block mt-0.5 fs-11 text-[var(--sy-amber)] line-clamp-2" data-testid="card-stall" [title]="card.stallTitle">{{ card.stall }}</span>
                          }
                          @if (card.leaseMachine || card.leaseAgent) {
                            <span class="block mt-0.5 fs-11 text-[var(--sy-text-muted)] truncate" data-testid="lease">{{ leaseLine(card) }}</span>
                          }
                          @if (card.attempt > 1) {
                            <span class="block mt-0.5 fs-11 text-[var(--sy-text-muted)]" data-testid="attempt-count">attempt {{ card.attempt }}</span>
                          }
                          @if (card.digest) {
                            <span class="block mt-0.5 fs-11 text-[var(--sy-text-muted)] truncate" data-testid="digest-line">{{ card.digest }}</span>
                          }
                          @if (card.blockers.length) {
                            <span class="mt-1 flex flex-wrap gap-1">
                              @for (b of card.blockers; track b.id) {
                                <span class="inline-flex items-center gap-1 rounded-full bg-[var(--sy-surface-1)] px-1.5 py-0.5 fs-10 text-[var(--sy-text-secondary)]" data-testid="blocker-chip">blocked by <sy-issue-id [label]="b.label" /></span>
                              }
                            </span>
                          }
                        } @else {
                          <span class="block mt-0.5 fs-11 truncate" [class.text-[var(--sy-amber)]]="card.work?.stale" [class.text-[var(--sy-text-muted)]]="!card.work?.stale">{{ cardSub(card) }}</span>
                        }
                      </button>
                    }
                  </div>
                }
              </div>
            }
          </div>
          @if (empty()) {
            <p class="mt-6 text-center fs-12.5 text-[var(--sy-text-muted)]" data-testid="plan-empty">Nothing on the board. Create an issue, or queue a task from Work.</p>
          }
        } @else {
          <table class="sy-work-list w-full fs-12.5" data-testid="work-list">
            <caption class="sy-sr-only">Work by state</caption>
            <thead>
              <tr>
                <th scope="col">State</th>
                <th scope="col">Work</th>
                <th scope="col">Lane</th>
                <th scope="col">Agent</th>
                <th scope="col">Machine</th>
                <th scope="col">Now</th>
              </tr>
            </thead>
            @for (c of board().columns; track c) {
              <tbody>
                <tr>
                  <th colspan="6" scope="rowgroup" class="sy-list-group">{{ labels[c] }} · {{ countOf(c) }}</th>
                </tr>
                @for (card of columnCards(c); track card.id) {
                  <tr class="cursor-pointer hover:bg-[var(--sy-raised)]" [class.bg-[var(--sy-blue-soft)]]="isSelected(card)" [class.opacity-55]="card.blocked" [attr.data-row]="card.sid" [attr.data-blocked]="card.blocked ? 'true' : null" (click)="selectCard(card)">
                    <td>
                      @if (card.work) {
                        <sy-control-label [label]="card.work.control" [fixed]="true" />
                      } @else {
                        <span class="text-[var(--sy-text-secondary)]">{{ card.priority }}</span>
                      }
                    </td>
                    <td>
                      <button type="button" class="sy-focusable text-left text-[var(--sy-text)] rounded-sm" (click)="$event.stopPropagation(); selectCard(card)">
                        <sy-issue-id class="fs-10.5 text-[var(--sy-text-muted)] mr-1.5" [label]="card.label" [note]="card.labelNote" />{{ card.title }}
                      </button>
                      @for (b of card.blockers; track b.id) {
                        <span class="ml-1.5 inline-flex items-center gap-1 rounded-full bg-[var(--sy-surface-1)] px-1.5 py-0.5 fs-10 text-[var(--sy-text-secondary)]" data-testid="blocker-chip">blocked by <sy-issue-id [label]="b.label" /></span>
                      }
                    </td>
                    <td class="text-[var(--sy-text-secondary)]">{{ card.priority === 'P0' || (card.work && work.isExpedited(card.id)) ? '⚑ ' : '' }}{{ card.laneName }}</td>
                    <td class="text-[var(--sy-text-secondary)]">{{ card.agent }}</td>
                    <td class="text-[var(--sy-text-secondary)]">{{ card.machine || card.leaseMachine }}</td>
                    <td class="text-[var(--sy-text-muted)] max-w-[320px] truncate">{{ card.waiting ? 'Waiting for you' : card.stall || card.digest || card.now }}</td>
                  </tr>
                }
              </tbody>
            }
          </table>
        }
      </main>

      @if (ui.panelOpen('plan', 'right')) {
        <aside
          class="relative hidden lg:flex flex-col shrink-0 bg-[var(--sy-bg-chrome)] border-l border-[var(--sy-hairline)]"
          [style.width.px]="reviewWidth()"
          aria-label="Review"
        >
          <sy-pane-sash
            side="right"
            label="Review"
            [width]="reviewWidth()"
            [minWidth]="reviewSpec.minWidth"
            [maxWidth]="reviewMaxWidth()"
            (resize)="ui.setPanelWidth('plan', 'right', $event, false)"
            (resizeEnd)="ui.persistPanelWidths()"
            (reset)="ui.resetPanelWidth('plan', 'right')"
          />
          @if (selectedIssue(); as tk) {
            <sy-issue-panel class="flex-1" [issue]="tk" />
          } @else {
            <sy-review-panel class="flex-1" [item]="selectedWork()" />
          }
        </aside>
      }
    </div>

    @if (selectedIssue(); as tk) {
      <div class="lg:hidden fixed inset-0 z-40 flex justify-end" role="dialog" aria-modal="true" aria-label="Issue">
        <div class="sy-backdrop absolute inset-0" (click)="clear()"></div>
        <div class="sy-drawer-bottom relative z-10 w-full max-w-[440px] h-full bg-[var(--sy-bg-chrome)] flex flex-col">
          <sy-issue-panel class="flex-1" [issue]="tk" />
        </div>
      </div>
    } @else if (selectedWork(); as it) {
      <div class="lg:hidden fixed inset-0 z-40 flex justify-end" role="dialog" aria-modal="true" aria-label="Review">
        <div class="sy-backdrop absolute inset-0" (click)="clear()"></div>
        <div class="sy-drawer-bottom relative z-10 w-full max-w-[440px] h-full bg-[var(--sy-bg-chrome)] flex flex-col">
          <sy-review-panel class="flex-1" [item]="it" />
        </div>
      </div>
    }

    @if (creating()) {
      <sy-new-issue-dialog (closed)="creating.set(false)" />
    }
  `,
  styles: `
    .sy-board {
      display: grid;
      grid-template-columns: 148px repeat(var(--board-cols, 5), minmax(160px, 1fr));
      column-gap: 8px;
      min-width: 960px;
    }
    .sy-board-head {
      padding: 4px 2px 6px;
      border-bottom: 1px solid var(--sy-hairline);
      font-size: calc(var(--sy-fs) * 11.5);
      text-transform: uppercase;
      letter-spacing: 0.05em;
      color: var(--sy-text-secondary);
    }
    .sy-work-card {
      display: block;
      width: 100%;
      text-align: left;
      padding: 8px 10px;
      border: 0;
      border-radius: var(--sy-radius-md);
      background: var(--sy-surface-2);
      color: inherit;
      cursor: pointer;
      transition: background-color var(--sy-dur-fast) var(--sy-ease-out);
    }
    .sy-work-card:hover {
      background: var(--sy-surface-3);
    }
    .sy-work-card:focus-visible {
      outline: none;
      background-color: var(--sy-focus-bg);
    }
    .sy-work-card-selected {
      box-shadow: inset 0 0 0 1px var(--sy-blue);
    }
    .sy-work-card-blocked {
      opacity: 0.55;
    }
    .sy-work-list th,
    .sy-work-list td {
      padding: 6px 8px;
      text-align: left;
      border-bottom: 1px solid var(--sy-hairline);
    }
    .sy-work-list thead th {
      font-size: calc(var(--sy-fs) * 11);
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.05em;
      color: var(--sy-text-muted);
    }
    .sy-list-group {
      padding-top: 14px !important;
      font-size: calc(var(--sy-fs) * 11.5);
      font-weight: 600;
      color: var(--sy-text-secondary);
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-work-card {
        transition: none;
      }
    }
  `,
})
export class PlanViewComponent {
  readonly toggleViewShortcut = shortcutLabel('b', false, isApplePlatform());
  readonly work = inject(WorkStore);
  readonly ui = inject(ViewUiStore);
  private readonly decisions = inject(DecisionsStore);
  private readonly fleet = inject(FleetStore);
  private readonly stalls = inject(StallStore);
  readonly discovery = inject(ProjectDiscoveryStore);
  readonly discoveryPreviewNames = computed(() => {
    const names = this.discovery.proposals().map((p) => p.suggested_name || p.key);
    return names.length <= 3 ? names.join(', ') : `${names.slice(0, 3).join(', ')} +${names.length - 3} more`;
  });
  readonly issues = inject(IssueStore);
  private readonly router = inject(Router);
  readonly labels = COLUMN_LABELS;

  readonly sid = toSignal(inject(ActivatedRoute).paramMap.pipe(map((p) => routeSid(p.get('sid') ?? ''))), { initialValue: '' });
  readonly view = signal<'board' | 'list'>(isPhoneWidth() ? 'list' : loadView());
  readonly laneChoice = signal<SwimlaneBy | null>(loadLane());
  readonly showBacklog = signal(false);
  readonly showClosed = signal(false);
  readonly creating = signal(false);
  readonly laneBy = computed(() => this.laneChoice() ?? defaultLaneBy(this.issues.issues()));

  readonly board = computed(() =>
    buildIssueBoard({
      issues: this.issues.issues(),
      edges: this.issues.edges(),
      digests: this.issues.digests(),
      projects: this.fleet.projects(),
      workers: this.fleet.workersById(),
      tasks: this.fleet.tasks(),
      adHoc: this.work.items(),
      taskActivity: (id) => this.work.taskActivity(id),
      issueStall: (tk) => (tk.lease?.task_id ? this.stalls.forTask(tk.lease.task_id) : undefined) ?? this.stalls.byIssue()[tk.id],
      now: this.stalls.now(),
      expedited: (id) => this.work.isExpedited(id),
      laneBy: this.laneBy(),
      showBacklog: this.showBacklog(),
      showClosed: this.showClosed(),
    }),
  );

  readonly selectedIssue = computed(() => {
    const sid = this.sid();
    if (!sid) return null;
    const tk = this.issues.bySid(sid);
    return tk ?? null;
  });
  readonly selectedWork = computed(() => {
    if (this.selectedIssue()) return null;
    const sid = this.sid();
    return sid ? (this.work.bySid(sid) ?? null) : null;
  });
  readonly missingSid = computed(() => {
    const sid = this.sid();
    if (!sid || this.selectedIssue() || this.selectedWork()) return '';
    if (!this.ui.workLoaded() || !this.issues.loaded()) return '';
    return sid;
  });

  readonly reviewSpec = VIEW_PANELS['plan'].right!;
  private readonly splitRow = viewChild.required<ElementRef<HTMLElement>>('splitRow');
  private readonly containerWidth = signal(0);
  readonly reviewWidth = computed(
    () =>
      fitSidePanels(this.containerWidth(), null, {
        preferred: this.ui.panelWidth('plan', 'right'),
        min: this.reviewSpec.minWidth,
        max: this.reviewSpec.maxWidth,
      }).right,
  );
  readonly reviewMaxWidth = computed(() => {
    const cw = this.containerWidth();
    if (cw <= 0) return this.reviewSpec.maxWidth;
    return Math.max(this.reviewSpec.minWidth, Math.min(this.reviewSpec.maxWidth, Math.floor(cw - MIN_MAIN_WIDTH)));
  });

  readonly empty = computed(() => this.board().columns.every((c) => this.countOf(c) === 0));

  constructor() {
    // Opening a card reveals the Review panel if the user hid it (as VS Code reveals a view).
    effect(() => {
      if (this.sid()) untracked(() => this.ui.setPanel('plan', 'right', true));
    });
    const doc = inject(DOCUMENT);
    const onKey = (ev: KeyboardEvent) => {
      const target = ev.target as HTMLElement | null;
      const typing = target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.tagName === 'SELECT' || target.isContentEditable);
      if (typing) return;
      if ((ev.metaKey || ev.ctrlKey) && !ev.altKey && ev.key.toLowerCase() === 'b') {
        ev.preventDefault();
        this.setView(this.view() === 'board' ? 'list' : 'board');
      }
    };
    doc.addEventListener('keydown', onKey);
    const destroyRef = inject(DestroyRef);
    destroyRef.onDestroy(() => doc.removeEventListener('keydown', onKey));
    afterNextRender(() => {
      const row = this.splitRow().nativeElement;
      const measure = () => this.containerWidth.set(row.clientWidth);
      measure();
      if (typeof ResizeObserver === 'undefined') return;
      const observer = new ResizeObserver(measure);
      observer.observe(row);
      destroyRef.onDestroy(() => observer.disconnect());
    });
  }

  /** New task: the project the board is showing (docs/design/work-context.md). */
  newTaskContext(): EntryContext {
    return boardContext(this.selectedIssue());
  }

  countOf(c: BoardColumn): number {
    return this.board().lanes.reduce((n, l) => n + l.cells[c].length, 0);
  }

  columnCards(c: BoardColumn): BoardCard[] {
    return this.board().lanes.flatMap((l) => l.cells[c]);
  }

  isSelected(card: BoardCard): boolean {
    const sid = this.sid();
    return !!sid && (sid === card.sid || sid === card.id);
  }

  leaseLine(card: BoardCard): string {
    return [card.leaseMachine, card.leaseAgent].filter(Boolean).join(' · ');
  }

  cardSub(card: BoardCard): string {
    const it = card.work;
    if (!it) return card.now;
    const who = it.sessionKind === 'terminal' ? 'terminal' : it.agent;
    const tail = it.stale ? 'machine not reporting' : it.column === 'running' || it.column === 'awaiting_decision' || it.column === 'queued' ? it.now : '';
    return [who, it.machine, tail].filter(Boolean).join(' · ');
  }

  selectCard(card: BoardCard): void {
    if (card.kind !== 'issue' && card.work) {
      const it = card.work;
      const e = (it.column === 'awaiting_decision' || it.column === 'review') && (it.column as WorkColumn) ? this.decisions.entryFor(it.id) : undefined;
      if (e) {
        this.decisions.open(e.key);
        return;
      }
    }
    void this.router.navigate(['/plan', card.sid]);
  }

  clear(): void {
    void this.router.navigate(['/plan']);
  }

  setView(v: 'board' | 'list'): void {
    this.view.set(v);
    try {
      localStorage.setItem(VIEW_KEY, v);
    } catch {
      // ignore
    }
  }

  setLane(v: SwimlaneBy): void {
    this.laneChoice.set(v);
    try {
      localStorage.setItem(LANE_KEY, v);
    } catch {
      // ignore
    }
  }
}

function loadView(): 'board' | 'list' {
  try {
    return localStorage.getItem(VIEW_KEY) === 'list' ? 'list' : 'board';
  } catch {
    return 'board';
  }
}

function loadLane(): SwimlaneBy | null {
  try {
    const v = localStorage.getItem(LANE_KEY);
    if (v === 'epic' || v === 'initiative' || v === 'project') return v;
  } catch {
    // ignore
  }
  return null;
}
