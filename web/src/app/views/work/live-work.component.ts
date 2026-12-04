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
import { SPINNER_LABEL_COLORS, SPINNER_WORDS, SpinnerDetail, osMarkIcon } from '../../shared/spinner-logic';
import { SubagentState } from '../../core/models/activity.models';
import { ViewUiStore } from '../view-ui.store';
import { loadLevelOf } from '../../core/state/activity-logic';
import { LiveWorkView, MachineOsTooltip, SCOREBOARD_CATEGORIES, ScoreboardCategory, ScoreboardItem, StoryGroup, StoryLine, StoryMachine, StoryProject, buildMachineStory, buildStory, formatMachineOsTooltip, nextStoryTransitionAt, queuedLabel } from './live-work-logic';
import { ScoreboardDialogComponent } from './scoreboard-dialog.component';

const VIEW_KEY = 'syre.liveWork.view';

function loadView(): LiveWorkView {
  try {
    return localStorage.getItem(VIEW_KEY) === 'machine' ? 'machine' : 'project';
  } catch {
    return 'project';
  }
}

/**
 * Work's left pane, "Live work": the project story. Per project its name, the
 * orchestrator's headline (✦ marks orchestrator-written text), a segmented progress bar,
 * "N in flight on M machines · K queued", the in-flight lines (spinner, title, the 'now'
 * line coloured by state, the agent), the queue collapsed, and done lines fading out.
 * "Other work" holds observed sessions and your terminals. Needs-you items live only in the
 * right rail: an asking line links to the shared Needs-you dialog instead.
 */
@Component({
  selector: 'sy-live-work',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [NgTemplateOutlet, TooltipDirective, IconComponent, ActivitySpinnerComponent, HeatAvatarComponent, ContextMenuDirective, SyMotionReadyDirective, SyFlipGroupDirective, ScoreboardDialogComponent],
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
        Every agent session on your machines shows up here, whether the orchestrator started it or you did, grouped by project or machine.
      </p>
    } @else if (story().length === 0) {
      <p class="px-4 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]" data-testid="live-work-empty">
        Nothing is running. Ask the orchestrator for something, or start a session.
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
                  @if (p.headlineByOrchestrator) {
                    <span class="fs-11 text-[var(--sy-text-muted)]" syTooltip="Headline written by the orchestrator" aria-hidden="true">✦</span>
                    <span class="sy-sr-only">(written by the orchestrator)</span>
                  }
                </p>
              }
              <div class="sy-lw-cats" role="group" [attr.aria-label]="p.name + ' status counts (last 24 hours)'" data-testid="project-scoreboard-strip">
                @for (cat of categories; track cat.id) {
                  @let count = p.counts[cat.id];
                  <button
                    type="button"
                    class="sy-focusable sy-lw-cat"
                    [class]="'sy-focusable sy-lw-cat sy-lw-cat-' + cat.id + (count > 0 ? ' sy-lw-cat-nonzero' : ' sy-lw-cat-zero')"
                    [attr.data-category]="cat.id"
                    [attr.aria-label]="cat.label + ': ' + count + ' in the last 24 hours'"
                    (click)="openScoreboard(p, cat.id)"
                  >
                    <span class="sy-lw-cat-label">{{ cat.label }}</span>
                    @if (count > 0) {
                      <span class="sy-lw-cat-badge font-mono-ide" [attr.data-testid]="'cat-count-' + cat.id" aria-hidden="true">{{ formatBadgeCount(count) }}</span>
                    }
                  </button>
                }
              </div>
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

    @if (activeScoreboardGroup(); as sbGroup) {
      <sy-scoreboard-dialog
        [group]="sbGroup"
        [initialCategory]="scoreboardCategory()"
        [now]="now()"
        (close)="closeScoreboard()"
        (selectItem)="onScoreboardSelect($event)"
      />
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
          <sy-spinner [state]="l.state" [machines]="l.machines" [agent]="agentIcon(l)" [agentMark]="true" [coarse]="l.coarse" [tps]="l.tps" [detail]="spinnerDetailFor(l)" [fading]="l.doneFading" />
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
              @if (l.nowByOrchestrator) {
                <span class="text-[var(--sy-text-muted)]" aria-hidden="true"> ✦</span>
              }
            </span>
          </span>
        </button>
        @if (l.children?.length) {
          <button
            type="button"
            class="sy-focusable sy-lw-child-toggle"
            [attr.aria-expanded]="!isChildrenCollapsed(l.key)"
            [attr.aria-label]="(isChildrenCollapsed(l.key) ? 'Expand ' : 'Collapse ') + l.children.length + ' child ' + (l.children.length === 1 ? 'session' : 'sessions')"
            [syTooltip]="isChildrenCollapsed(l.key) ? 'Show ' + l.children.length + ' child ' + (l.children.length === 1 ? 'session' : 'sessions') : 'Hide child sessions'"
            data-testid="children-toggle"
            (click)="toggleChildren(l.key, $event)"
          >
            <span aria-hidden="true">{{ isChildrenCollapsed(l.key) ? '▸' : '▾' }}</span>
            @if (isChildrenCollapsed(l.key)) {
              <span class="font-mono-ide">{{ l.children.length }}</span>
            }
          </button>
        }
        @if (l.state === 'asking') {
          <button type="button" class="sy-focusable sy-lw-ask" data-testid="line-needs-you" [attr.aria-label]="'Needs you: ' + l.title" (click)="openNeedsYou(l)">→ Needs you</button>
        }
      </div>
      @if (l.children?.length && !isChildrenCollapsed(l.key)) {
        <ul class="sy-lw-children" data-testid="child-lines">
          @for (c of l.children; track c.key) {
            <li>
              <ng-container *ngTemplateOutlet="childLineTpl; context: { $implicit: c }" />
            </li>
          }
        </ul>
      }
    </ng-template>

    <ng-template #childLineTpl let-c>
      <div class="sy-lw-line sy-lw-child-line" [class.sy-lw-active]="activeId() === c.id" [attr.data-work-item]="c.sid" [attr.data-state]="c.state" data-testid="child-line" [syContextMenu]="lineMenuFor(c)">
        <button
          type="button"
          class="sy-focusable sy-lw-open sy-lw-child-open"
          [attr.aria-current]="activeId() === c.id ? 'true' : null"
          [disabled]="!c.item"
          (click)="openLine(c)"
        >
          <sy-spinner [state]="c.state" [machines]="c.machines" [agent]="agentIcon(c)" [agentMark]="true" [coarse]="c.coarse" [tps]="c.tps" [size]="22" [detail]="spinnerDetailFor(c)" [fading]="c.doneFading" />
          <span class="flex-1 min-w-0">
            <span class="block truncate fs-12 text-[var(--sy-text-secondary)]" [syTooltip]="c.title">{{ c.title }}</span>
            <span
              class="sy-lw-now block truncate fs-11"
              [class.sy-lw-now-fading]="c.doneFading"
              [style.color]="colorOf(c)"
              [syTooltipTitle]="c.nowTooltipTitle"
              [syTooltip]="c.nowTitle"
              [syTooltipWrap]="!!c.nowWrap"
              data-testid="child-now"
            >
              <span class="sy-sr-only">{{ wordOf(c) }}: </span>{{ c.now }}
            </span>
          </span>
        </button>
        @if (c.children?.length) {
          <button
            type="button"
            class="sy-focusable sy-lw-child-toggle"
            [attr.aria-expanded]="!isChildrenCollapsed(c.key)"
            [attr.aria-label]="(isChildrenCollapsed(c.key) ? 'Expand ' : 'Collapse ') + c.children.length + ' child ' + (c.children.length === 1 ? 'session' : 'sessions')"
            data-testid="children-toggle"
            (click)="toggleChildren(c.key, $event)"
          >
            <span aria-hidden="true">{{ isChildrenCollapsed(c.key) ? '▸' : '▾' }}</span>
            @if (isChildrenCollapsed(c.key)) {
              <span class="font-mono-ide">{{ c.children.length }}</span>
            }
          </button>
        }
        @if (c.state === 'asking') {
          <button type="button" class="sy-focusable sy-lw-ask" data-testid="line-needs-you" [attr.aria-label]="'Needs you: ' + c.title" (click)="openNeedsYou(c)">→ Needs you</button>
        }
      </div>
      @if (c.children?.length && !isChildrenCollapsed(c.key)) {
        <ul class="sy-lw-children" data-testid="child-lines">
          @for (gc of c.children; track gc.key) {
            <li>
              <ng-container *ngTemplateOutlet="childLineTpl; context: { $implicit: gc }" />
            </li>
          }
        </ul>
      }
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
    .sy-lw-cats {
      display: grid;
      grid-template-columns: repeat(5, minmax(0, 1fr));
      gap: 4px;
      width: 100%;
      margin-top: 8px;
      margin-bottom: 2px;
    }
    .sy-lw-cat {
      position: relative;
      display: flex;
      align-items: center;
      justify-content: center;
      min-width: 0;
      width: 100%;
      height: 24px;
      padding: 0 2px;
      border: 1px solid rgba(255, 255, 255, 0.08);
      border-radius: var(--sy-radius-sm);
      background: rgba(255, 255, 255, 0.03);
      color: var(--sy-text-muted);
      font-size: calc(var(--sy-fs) * 10);
      font-weight: 500;
      white-space: nowrap;
      overflow: visible;
      cursor: pointer;
      transition: background 120ms ease, border-color 120ms ease, color 120ms ease;
    }
    :host-context([data-theme='light']) .sy-lw-cat {
      border-color: rgba(0, 0, 0, 0.09);
      background: rgba(0, 0, 0, 0.025);
    }
    .sy-lw-cat:hover {
      background: var(--sy-raised);
      color: var(--sy-text);
    }
    .sy-lw-cat-zero {
      opacity: 0.6;
    }
    .sy-lw-cat-zero:hover {
      opacity: 1;
    }
    .sy-lw-cat-label {
      display: block;
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
    .sy-lw-cat-badge {
      position: absolute;
      top: -7px;
      right: -2px;
      z-index: 1;
      pointer-events: none;
      display: inline-flex;
      align-items: center;
      justify-content: center;
      min-width: 15px;
      height: 14px;
      padding: 0 4px;
      border-radius: 999px;
      font-size: calc(var(--sy-fs) * 9.5);
      font-weight: 600;
      line-height: 1;
      white-space: nowrap;
      background: var(--sy-raised-strong);
      color: var(--sy-text);
      box-shadow: 0 1px 2px rgba(0, 0, 0, 0.35);
    }
    .sy-lw-cat-needsYou.sy-lw-cat-nonzero {
      background: var(--sy-amber-soft);
      border-color: var(--sy-amber-border);
      color: var(--sy-amber-fg);
    }
    .sy-lw-cat-needsYou .sy-lw-cat-badge {
      background: var(--sy-amber);
      color: #1b1406;
    }
    .sy-lw-cat-active.sy-lw-cat-nonzero {
      background: var(--sy-blue-soft);
      border-color: rgba(96, 165, 250, 0.35);
      color: var(--sy-blue);
    }
    .sy-lw-cat-active .sy-lw-cat-badge {
      background: var(--sy-blue);
      color: #ffffff;
    }
    .sy-lw-cat-queued.sy-lw-cat-nonzero {
      background: var(--sy-raised);
      border-color: var(--sy-raised-strong);
      color: var(--sy-text-secondary);
    }
    .sy-lw-cat-idle.sy-lw-cat-nonzero {
      background: var(--sy-raised);
      border-color: var(--sy-raised-strong);
      color: var(--sy-text-secondary);
    }
    .sy-lw-cat-done.sy-lw-cat-nonzero {
      background: var(--sy-green-soft);
      border-color: rgba(74, 222, 128, 0.3);
      color: #a8dbb3;
    }
    .sy-lw-cat-done .sy-lw-cat-badge {
      background: var(--sy-green);
      color: #0b2413;
    }
    :host-context([data-theme='light']) .sy-lw-cat-done.sy-lw-cat-nonzero {
      color: #145328;
    }
    :host-context([data-theme='light']) .sy-lw-cat-done .sy-lw-cat-badge {
      color: #ffffff;
    }
    :host-context([data-theme='light']) .sy-lw-cat-needsYou .sy-lw-cat-badge {
      color: #ffffff;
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
      box-shadow: inset 0 0 0 1px var(--sy-amber-border);
      color: var(--sy-amber-fg);
      font-size: calc(var(--sy-fs) * 11.5);
      white-space: nowrap;
      cursor: pointer;
    }
    .sy-lw-ask:hover {
      background: var(--sy-amber-soft-hover);
      color: var(--sy-amber-fg-hover);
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
    .sy-lw-child-toggle {
      flex: none;
      display: inline-flex;
      align-items: center;
      gap: 3px;
      margin-right: 4px;
      padding: 3px 6px;
      border: 0;
      border-radius: var(--sy-radius-sm);
      background: transparent;
      color: var(--sy-text-muted);
      font-size: calc(var(--sy-fs) * 11);
      cursor: pointer;
    }
    .sy-lw-child-toggle:hover {
      background: rgba(255, 255, 255, 0.07);
      color: var(--sy-text);
    }
    .sy-lw-children {
      margin: 1px 0 3px 26px;
      padding: 0 0 0 8px;
      list-style: none;
      border-left: 1px solid rgba(255, 255, 255, 0.08);
      display: flex;
      flex-direction: column;
      gap: 1px;
    }
    .sy-lw-child-open {
      gap: 8px;
      padding: 4px 8px 4px 6px;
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
  readonly ui = inject(ViewUiStore);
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
  readonly categories = SCOREBOARD_CATEGORIES;

  /** Ticks every 20 s so done lines fade and drop out, and scoreboard relative ages refresh. */
  readonly now = signal(Date.now());
  private readonly expanded = signal<Record<string, boolean>>({});
  private readonly collapsedChildren = signal<Record<string, boolean>>({});
  private readonly scoreboardGroupKey = signal<string | null>(null);
  readonly scoreboardCategory = signal<ScoreboardCategory>('done');
  readonly activeScoreboardGroup = computed<StoryGroup | null>(() => {
    const key = this.scoreboardGroupKey();
    if (!key) return null;
    return this.groups().find((g) => g.key === key) ?? null;
  });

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

  isChildrenCollapsed(key: string): boolean {
    return !!this.collapsedChildren()[key];
  }

  toggleChildren(key: string, event: Event): void {
    event.stopPropagation();
    this.collapsedChildren.update((m) => ({ ...m, [key]: !m[key] }));
  }

  /**
   * Spinner detail for a row: when its real child sessions are collapsed, merge any
   * active children into the orbiting dots so hidden child activity stays visible.
   */
  spinnerDetailFor(l: StoryLine): SpinnerDetail | null {
    const base = l.detail;
    if (!l.children?.length || !this.isChildrenCollapsed(l.key)) return base;
    const childDots: SubagentState[] = [];
    for (const c of l.children) {
      if (c.state === 'thinking' || c.state === 'working' || c.state === 'speaking' || c.state === 'asking') {
        childDots.push(c.state);
      }
    }
    if (!childDots.length) return base;
    return {
      shells: base?.shells ?? 0,
      shellsBusy: base?.shellsBusy ?? 0,
      subs: [...(base?.subs ?? []), ...childDots],
    };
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

  formatBadgeCount(n: number): string {
    return n.toLocaleString('en-US');
  }

  openScoreboard(g: StoryGroup, category: ScoreboardCategory): void {
    this.scoreboardGroupKey.set(g.key);
    this.scoreboardCategory.set(category);
  }

  closeScoreboard(): void {
    this.scoreboardGroupKey.set(null);
  }

  onScoreboardSelect(it: ScoreboardItem): void {
    this.closeScoreboard();
    if (it.category === 'needsYou') {
      const e = this.needsYou.entryFor(it.id);
      if (e) {
        this.needsYou.open(e.key);
        return;
      }
    }
    if (it.item) this.open.emit(it.item);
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
