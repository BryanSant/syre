import { NgTemplateOutlet } from '@angular/common';
import { ChangeDetectionStrategy, Component, DestroyRef, computed, effect, inject, input, output, signal } from '@angular/core';
import { FleetStore } from '../../core/state/fleet.store';
import { NeedsYouStore } from '../../core/state/needs-you.store';
import { WorkItem, countWorkerSlots, startOfToday } from '../../core/state/work-logic';
import { WorkStore } from '../../core/state/work.store';
import { ActivitySpinnerComponent, HeatAvatarComponent } from '../../shared/activity-spinner.component';
import { AGENT_MARKS } from '../../shared/agent-marks';
import { IconComponent } from '../../shared/icon.component';
import { SyFlipGroupDirective } from '../../shared/motion/flip-group.directive';
import { SyMotionReadyDirective } from '../../shared/motion/motion-ready.directive';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { ContextMenuDirective } from '../../shared/context-menu/context-menu.directive';
import { ContextMenuEntry, ContextMenuProvider } from '../../shared/context-menu/context-menu.models';
import { ContextMenuService } from '../../shared/context-menu/context-menu.service';
import { SPINNER_LABEL_COLORS, SPINNER_WORDS, osMarkIcon } from '../../shared/spinner-logic';
import { ModeUiStore } from '../mode-ui.store';
import { loadLevelOf } from '../../core/state/activity-logic';
import { LiveWorkView, MachineOsTooltip, StoryGroup, StoryLine, StoryMachine, StoryProject, buildMachineStory, buildStory, formatMachineOsTooltip, nextStoryTransitionAt, queuedLabel } from './live-work-logic';

const VIEW_KEY = 'syre.liveWork.view';

function loadView(): LiveWorkView {
  try {
    return localStorage.getItem(VIEW_KEY) === 'machine' ? 'machine' : 'project';
  } catch {
    return 'project';
  }
}

/**
 * Command's left pane, "Live work": the project story. Per project its name, the
 * executor's headline (✦ marks executor-written text), a segmented progress bar,
 * "N in flight on M machines · K queued", the in-flight lines (spinner, title, the 'now'
 * line coloured by state, the agent), the queue collapsed, and done lines fading out.
 * "Other work" holds observed sessions and your terminals. Needs-you items live only in the
 * right rail: an asking line links to the shared Needs-you dialog instead.
 */
@Component({
  selector: 'sy-live-work',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [NgTemplateOutlet, TooltipDirective, IconComponent, ActivitySpinnerComponent, HeatAvatarComponent, ContextMenuDirective, SyMotionReadyDirective, SyFlipGroupDirective],
  host: { class: 'flex flex-col min-h-0' },
  template: `
    <div class="flex items-center justify-between gap-2 px-4 pt-3 pb-2 shrink-0">
      <h2 class="m-0 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]" id="sy-live-work-heading">Live work</h2>
      @if (!ui.firstRun()) {
        <div class="sy-lw-seg" role="group" aria-label="Group live work by" data-testid="live-work-view">
          @for (v of views; track v.id) {
            <button type="button" class="sy-focusable sy-lw-seg-btn" [attr.aria-pressed]="view() === v.id" [attr.data-view]="v.id" (click)="setView(v.id)">{{ v.label }}</button>
          }
        </div>
      }
    </div>
    @if (ui.firstRun()) {
      <p class="px-4 fs-13 leading-relaxed text-[var(--sy-text-secondary)]" data-testid="live-work-empty">
        Every agent session on your machines shows up here, whether the executor started it or you did, grouped by project or machine.
      </p>
    } @else if (story().length === 0) {
      <p class="px-4 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]" data-testid="live-work-empty">
        Nothing is running. Ask the executor for something, or start a session.
      </p>
      <div class="px-3 pt-2 flex flex-wrap gap-1.5">
        <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" (click)="ui.newSession('chat')"><app-icon name="plus" [size]="12" />Agent chat</button>
      </div>
    } @else {
      <nav class="sy-lw-scroll flex-1 min-h-0 overflow-y-auto px-2 pb-3" aria-labelledby="sy-live-work-heading" data-testid="live-work" syMotionReady [syMotionReset]="view()" syFlipGroup [syFlipTrigger]="groups()" [syFlipReset]="view()" [syFlipFadeNew]="false">
        @for (p of groups(); track p.key) {
          <section class="sy-lw-project sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave" [attr.aria-labelledby]="'sy-lw-' + p.key" [attr.data-project]="view() === 'project' ? p.name : null" [attr.data-machine]="view() === 'machine' ? p.name : null">
            <div class="sy-row-inner">
            <div class="px-2 flex flex-col gap-[3px]">
              <div class="flex items-center gap-2">
                @if (machineOf(p); as m) {
                  @if (m.machine) {
                    <sy-heat-avatar [machine]="m.machine" [size]="16" shape="round" />
                  }
                }
                <h3 class="m-0 fs-13.5 font-semibold text-[var(--sy-text)] truncate" [id]="'sy-lw-' + p.key">{{ p.name }}</h3>
                @if (machineOf(p); as m) {
                  @if (statusText(m); as st) {
                    <span class="fs-11 text-[var(--sy-text-muted)] shrink-0" data-testid="machine-status">{{ st }}</span>
                  }
                }
                @if (p.total) {
                  <span class="ml-auto font-mono-ide fs-11 text-[var(--sy-text-muted)] shrink-0">{{ p.total }} {{ p.total === 1 ? 'task' : 'tasks' }}</span>
                }
              </div>
              @if (p.headline) {
                <p class="m-0 fs-12.5 leading-snug text-[var(--sy-text-secondary)]" data-testid="project-headline">
                  {{ p.headline }}
                  @if (p.headlineByExecutor) {
                    <span class="fs-11 text-[var(--sy-text-muted)]" syTooltip="Headline written by the executor" aria-hidden="true">✦</span>
                    <span class="sy-sr-only">(written by the executor)</span>
                  }
                </p>
              }
              @if (p.total) {
                <span class="sy-lw-bar" role="img" [attr.aria-label]="barLabel(p)" data-testid="project-bar">
                  @if (p.bar.done) {
                    <span [style.flex-grow]="p.bar.done" class="bg-[var(--sy-green)]"></span>
                  }
                  @if (p.bar.running) {
                    <span [style.flex-grow]="p.bar.running" class="bg-[#c9cbd1]"></span>
                  }
                  @if (p.bar.needsYou) {
                    <span [style.flex-grow]="p.bar.needsYou" class="bg-[var(--sy-amber)]"></span>
                  }
                  @if (p.bar.queued) {
                    <span [style.flex-grow]="p.bar.queued" class="bg-white/[0.12]"></span>
                  }
                </span>
              }
              <span class="fs-11 text-[var(--sy-text-muted)]" data-testid="project-summary">{{ p.summary }}</span>
            </div>
            <ul class="m-0 mt-1 p-0 list-none flex flex-col gap-px">
              @for (l of p.inFlight; track l.key) {
                <li class="sy-row" [attr.data-flip-id]="l.key" animate.enter="sy-row-enter" animate.leave="sy-row-leave">
                  <div class="sy-row-inner">
                    <ng-container *ngTemplateOutlet="lineTpl; context: { $implicit: l }" />
                  </div>
                </li>
              }
              @if (p.queued.length) {
                <li class="sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave">
                  <div class="sy-row-inner">
                    <button
                      type="button"
                      class="sy-focusable sy-lw-more"
                      [attr.aria-expanded]="isExpanded(p.key)"
                      [attr.aria-controls]="'sy-lw-q-' + p.key"
                      data-testid="queued-toggle"
                      (click)="toggle(p.key)"
                    >
                      <span aria-hidden="true">{{ isExpanded(p.key) ? '▾' : '▸' }}</span>
                      <span class="truncate">{{ isExpanded(p.key) ? 'hide queued' : queued(p) }}</span>
                    </button>
                  </div>
                </li>
                @if (isExpanded(p.key)) {
                  <li class="sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave" [id]="'sy-lw-q-' + p.key">
                    <div class="sy-row-inner">
                      <ul class="m-0 p-0 list-none flex flex-col gap-px">
                        @for (l of p.queued; track l.key) {
                          <li class="sy-row" [attr.data-flip-id]="l.key" animate.enter="sy-row-enter" animate.leave="sy-row-leave">
                            <div class="sy-row-inner">
                              <ng-container *ngTemplateOutlet="lineTpl; context: { $implicit: l }" />
                            </div>
                          </li>
                        }
                      </ul>
                    </div>
                  </li>
                }
              }
              @for (l of p.done; track l.key) {
                <li class="sy-row" [attr.data-flip-id]="l.key" animate.enter="sy-row-enter" animate.leave="sy-row-leave" data-testid="done-line">
                  <div class="sy-row-inner" [style.opacity]="l.opacity">
                    <ng-container *ngTemplateOutlet="lineTpl; context: { $implicit: l }" />
                  </div>
                </li>
              }
            </ul>
            </div>
          </section>
        }
      </nav>
    }

    <ng-template #lineTpl let-l>
      <div class="sy-lw-line" [class.sy-lw-active]="activeId() === l.id" [attr.data-work-item]="l.sid" [attr.data-state]="l.state" [syContextMenu]="lineMenuFor(l)">
        <button
          type="button"
          class="sy-focusable sy-lw-open"
          [attr.aria-current]="activeId() === l.id ? 'true' : null"
          [disabled]="!l.item"
          (click)="openLine(l)"
        >
          @let tip = osTip(l);
          <span class="sy-lw-os" [syTooltipTitle]="tip.title" [syTooltip]="tip.body" data-testid="live-os">
            @if (osIcon(l); as icon) {
              <app-icon [name]="icon" [size]="15" />
            } @else {
              <app-icon name="monitor" [size]="14" class="opacity-45" />
            }
            <span class="sy-sr-only">{{ tip.title }}:</span>
          </span>
          <sy-spinner [state]="l.state" [machines]="l.machines" [agent]="agentIcon(l)" [agentMark]="true" [coarse]="l.coarse" [tps]="l.tps" [detail]="l.detail" [fading]="l.doneFading" />
          <span class="flex-1 min-w-0">
            <span class="block truncate fs-12.5 text-[var(--sy-text)]" [syTooltip]="l.title">{{ l.title }}</span>
            @if (view() === 'machine' && l.project) {
              <span class="block truncate fs-11 text-[var(--sy-text-muted)]" data-testid="live-project">{{ l.project }}</span>
            }
            <span
              class="sy-lw-now block truncate fs-11.5"
              [class.sy-lw-now-fading]="l.doneFading"
              [attr.data-done-fading]="l.doneFading ? 'true' : null"
              [style.color]="colorOf(l)"
              [syTooltipTitle]="l.nowTooltipTitle"
              [syTooltip]="l.nowTitle"
              [syTooltipWrap]="!!l.nowWrap"
              data-testid="live-now"
            >
              <span class="sy-sr-only">{{ wordOf(l) }}: </span>{{ l.now }}
              @if (l.nowByExecutor) {
                <span class="text-[var(--sy-text-muted)]" aria-hidden="true"> ✦</span>
              }
            </span>
          </span>
        </button>
        @if (l.state === 'asking') {
          <button type="button" class="sy-focusable sy-lw-ask" data-testid="line-needs-you" [attr.aria-label]="'Needs you: ' + l.title" (click)="openNeedsYou(l)">→ Needs you</button>
        }
      </div>
    </ng-template>
  `,
  styles: `
    .sy-lw-scroll {
      scrollbar-gutter: stable;
    }
    .sy-lw-os {
      display: inline-flex;
      flex: none;
      align-items: center;
      justify-content: center;
      width: 16px;
      color: var(--sy-text-secondary);
    }
    .sy-lw-seg {
      display: inline-flex;
      padding: 2px;
      gap: 2px;
      border-radius: var(--sy-radius-md);
      background: rgba(255, 255, 255, 0.05);
    }
    .sy-lw-seg-btn {
      padding: 2px 8px;
      border: 0;
      border-radius: var(--sy-radius-sm);
      background: transparent;
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 11.5);
      cursor: pointer;
    }
    .sy-lw-seg-btn[aria-pressed='true'] {
      background: var(--sy-blue-soft);
      color: var(--sy-text);
    }
    .sy-lw-project {
      padding: 10px 0 6px;
      border-top: 1px solid rgba(255, 255, 255, 0.05);
    }
    .sy-lw-project:first-child {
      border-top: 0;
      padding-top: 2px;
    }
    .sy-lw-bar {
      display: flex;
      height: 5px;
      margin-top: 3px;
      border-radius: 3px;
      overflow: hidden;
      background: rgba(255, 255, 255, 0.05);
    }
    .sy-lw-bar > span {
      flex-basis: 0;
    }
    .sy-lw-line {
      display: flex;
      align-items: center;
      border-radius: var(--sy-radius-md);
    }
    .sy-lw-line:hover,
    .sy-lw-line.sy-lw-active {
      background: rgba(255, 255, 255, 0.05);
    }
    .sy-lw-line.sy-lw-active {
      background: var(--sy-blue-soft);
    }
    .sy-lw-open {
      flex: 1;
      min-width: 0;
      display: flex;
      align-items: center;
      gap: 10px;
      padding: 6px 8px 6px 10px;
      border: 0;
      border-radius: var(--sy-radius-md);
      background: transparent;
      text-align: left;
      cursor: pointer;
    }
    .sy-lw-open:disabled {
      cursor: default;
    }
    .sy-lw-ask {
      flex: none;
      margin-right: 6px;
      padding: 3px 7px;
      border: 0;
      border-radius: var(--sy-radius-sm);
      background: var(--sy-amber-soft);
      color: #e9c27f;
      font-size: calc(var(--sy-fs) * 11.5);
      white-space: nowrap;
      cursor: pointer;
    }
    .sy-lw-ask:hover {
      background: rgba(224, 168, 76, 0.24);
    }
    .sy-lw-more {
      display: flex;
      align-items: center;
      gap: 6px;
      width: 100%;
      padding: 6px 8px 6px 14px;
      border: 0;
      border-radius: var(--sy-radius-md);
      background: transparent;
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 12);
      text-align: left;
      cursor: pointer;
    }
    .sy-lw-more:hover {
      background: rgba(255, 255, 255, 0.05);
    }
    .sy-lw-now {
      transition: opacity 550ms ease-out;
    }
    .sy-lw-now.sy-lw-now-fading {
      opacity: 0;
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-lw-now {
        transition: none;
      }
    }
  `,
})
export class LiveWorkComponent {
  readonly activeId = input('');
  readonly open = output<WorkItem>();
  readonly ui = inject(ModeUiStore);
  private readonly contextMenu = inject(ContextMenuService);

  lineMenuFor(l: StoryLine): ContextMenuProvider {
    return () => {
      const items: ContextMenuEntry[] = [
        {
          id: 'lw-open',
          label: 'Open Session',
          disabled: !l.item,
          action: () => this.openLine(l),
        },
      ];
      if (l.state === 'asking') {
        items.push({
          id: 'lw-needs-you',
          label: 'Respond (Needs You)',
          icon: 'bell',
          action: () => this.openNeedsYou(l),
        });
      }
      items.push(
        { type: 'separator' },
        {
          id: 'lw-copy-title',
          label: 'Copy Title',
          icon: 'copy',
          action: () => this.contextMenu.copyText(l.title),
        },
      );
      if (l.sid) {
        items.push({
          id: 'lw-copy-sid',
          label: 'Copy Session ID',
          icon: 'link',
          action: () => this.contextMenu.copyText(l.sid!),
        });
      }
      return items;
    };
  }
  private readonly work = inject(WorkStore);
  private readonly fleet = inject(FleetStore);
  private readonly needsYou = inject(NeedsYouStore);
  readonly colors = SPINNER_LABEL_COLORS;
  readonly words = SPINNER_WORDS;

  /** Ticks every 20 s so done lines fade and drop out. */
  private readonly now = signal(Date.now());
  private readonly expanded = signal<Record<string, boolean>>({});

  readonly story = computed<StoryProject[]>(() => {
    const now = this.now();
    return buildStory({
      groups: this.work.projectGroups(),
      items: this.work.byId(),
      allItems: this.work.items(),
      workers: this.fleet.workersById(),
      heat: this.fleet.heatByWorker(),
      now,
      today: startOfToday(now),
      terminalActivity: (id) => this.work.taskActivity(id),
    });
  });

  /** The grouping, a per-viewer preference that survives reloads. */
  readonly view = signal<LiveWorkView>(loadView());
  readonly views: { id: LiveWorkView; label: string }[] = [
    { id: 'project', label: 'Project' },
    { id: 'machine', label: 'Machine' },
  ];

  /** What the rail lists: projects, or the same lines regrouped by machine. */
  readonly groups = computed<StoryGroup[]>(() =>
    this.view() === 'machine' ? buildMachineStory(this.story(), { workers: this.fleet.workersById(), heat: this.fleet.heatByWorker() }) : this.story(),
  );

  constructor() {
    const t = setInterval(() => this.now.set(Date.now()), 20_000);
    inject(DestroyRef).onDestroy(() => clearInterval(t));
    // Schedule an exact wakeup for the earliest upcoming 1-minute done-hold or fade-out boundary.
    effect((onCleanup) => {
      const nextAt = nextStoryTransitionAt(this.story());
      if (nextAt == null) return;
      const delay = Math.max(16, nextAt - Date.now());
      const timer = setTimeout(() => this.now.set(Date.now()), delay);
      onCleanup(() => clearTimeout(timer));
    });
  }

  setView(v: LiveWorkView): void {
    this.view.set(v);
    try {
      localStorage.setItem(VIEW_KEY, v);
    } catch {
      // storage unavailable: the choice holds for this visit
    }
  }

  /** The machine behind a Machine-view group, or null for a project. */
  machineOf(g: StoryGroup): StoryMachine | null {
    return 'status' in g ? g : null;
  }

  /** Active slot count per worker, matching FleetStripComponent. */
  private readonly slotsByWorker = computed(() => countWorkerSlots(this.fleet.tasks(), this.work.items()));

  /** "online · medium 55%", "offline", "not reporting"; blank for the unassigned group. */
  statusText(m: StoryMachine): string {
    if (m.status === 'offline') return 'offline';
    if (m.status === 'unreported') return 'not reporting';
    if (m.status === 'none') return '';
    const h = m.machine?.heat;
    return h == null ? 'online' : `online · ${loadLevelOf(h)} ${Math.round(h * 100)}%`;
  }

  isExpanded(key: string): boolean {
    return !!this.expanded()[key];
  }

  toggle(key: string): void {
    this.expanded.update((m) => ({ ...m, [key]: !m[key] }));
  }

  queued(p: StoryGroup): string {
    return queuedLabel(p);
  }

  barLabel(p: StoryGroup): string {
    const b = p.bar;
    return `${b.done} done today, ${b.running} running, ${b.needsYou} need you, ${b.queued} queued`;
  }

  colorOf(l: StoryLine): string {
    return this.colors[l.state];
  }

  wordOf(l: StoryLine): string {
    return this.words[l.state];
  }

  openLine(l: StoryLine): void {
    if (l.item) this.open.emit(l.item);
  }

  openNeedsYou(l: StoryLine): void {
    const e = this.needsYou.entryFor(l.id);
    if (e) this.needsYou.open(e.key);
    else this.openLine(l);
  }

  /** The machine's OS mark ("os-darwin", "os-windows", "os-linux"), or "" if unknown/unplaced. */
  osIcon(l: StoryLine): string {
    return osMarkIcon(l.machines[0]?.os);
  }

  /** Multi-line machine + agent tooltip shown when hovering the OS icon. */
  osTip(l: StoryLine): MachineOsTooltip {
    const w = l.workerId ? this.fleet.workersById()[l.workerId] : undefined;
    const h = w && w.status === 'online' ? this.fleet.heatByWorker()[w.id] : undefined;
    const active = w ? (this.slotsByWorker().get(w.id) ?? w.active_tasks ?? 0) : 0;
    return formatMachineOsTooltip(w, h, l.agent, active);
  }

  /** The agent's own mark (agent-marks), or the shell icon for a terminal. */
  agentIcon(l: StoryLine): string {
    return AGENT_MARKS[l.agent] ? l.agent : 'shell';
  }
}
