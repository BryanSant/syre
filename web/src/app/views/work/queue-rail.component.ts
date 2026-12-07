import { NgTemplateOutlet } from '@angular/common';
import { ChangeDetectionStrategy, Component, DestroyRef, computed, effect, inject, input, output, signal } from '@angular/core';
import { FleetStore } from '../../core/state/fleet.store';
import { ControlStore } from '../../core/state/control.store';
import { DecisionsStore } from '../../core/state/decisions.store';
import { IssueStore } from '../../core/state/issue.store';
import { ApiClientService } from '../../core/services/api-client.service';
import { QueueItem } from '../../core/models/syre.models';
import { LabeledIssue } from '../../core/models/issue-label';
import { WorkItem, countWorkerSlots, startOfToday } from '../../core/state/work-logic';
import { WorkStore } from '../../core/state/work.store';
import { ActivitySpinnerComponent, LoadAvatarComponent } from '../../shared/activity-spinner.component';
import { AGENT_MARKS } from '../../shared/agent-marks';
import { IconComponent } from '../../shared/icon.component';
import { IssueIdComponent } from '../../shared/issue-id.component';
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
import { MachineOsTooltip, QueueView, SCOREBOARD_CATEGORIES, ScoreboardCategory, ScoreboardItem, StoryGroup, StoryLine, StoryMachine, StoryProject, buildMachineStory, buildStory, formatMachineOsTooltip, formatPredictedPlacement, formatWaitBadge, nextStoryTransitionAt, queuedLabel } from './queue-logic';
import { ScoreboardDialogComponent } from './scoreboard-dialog.component';

const VIEW_KEY = 'syre.queue.view';

function loadView(): QueueView {
  try {
    return localStorage.getItem(VIEW_KEY) === 'machine' ? 'machine' : 'project';
  } catch {
    return 'project';
  }
}

/**
 * Work's left pane, "Queue": the project story. Per project its name, the
 * orchestrator's headline (✦ marks orchestrator-written text), a segmented progress bar,
 * "N in flight on M machines · K queued", the in-flight lines (spinner, title, the 'now'
 * line coloured by state, the agent), the queue collapsed, and done lines fading out.
 * "Other work" holds observed sessions and your terminals. Decisions live only in the
 * right rail: an asking line links to the shared Decisions dialog instead.
 */
@Component({
  selector: 'sy-queue-rail',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [NgTemplateOutlet, TooltipDirective, IconComponent, IssueIdComponent, ActivitySpinnerComponent, LoadAvatarComponent, ContextMenuDirective, SyMotionReadyDirective, SyFlipGroupDirective, ScoreboardDialogComponent],
  host: { class: 'flex flex-col min-h-0' },
  template: `
    <div class="flex items-center justify-between gap-2 px-4 pt-3 pb-2 shrink-0">
      <h2 class="m-0 fs-11.5 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]" id="sy-queue-heading">Work Queue</h2>
      @if (!ui.firstRun()) {
        <div class="sy-queue-seg" role="group" aria-label="Group queue by" data-testid="queue-view">
          @for (v of views; track v.id) {
            <button type="button" class="sy-focusable sy-queue-seg-btn" [attr.aria-pressed]="view() === v.id" [attr.data-view]="v.id" (click)="setView(v.id)">{{ v.label }}</button>
          }
        </div>
      }
    </div>
    @if (ui.firstRun()) {
      <p class="px-4 fs-13 leading-relaxed text-[var(--sy-text-secondary)]" data-testid="queue-empty">
        Every agent session on your machines shows up here, whether the orchestrator started it or you did, grouped by project or machine.
      </p>
    } @else if (story().length === 0 && upNext().length === 0) {
      <p class="px-4 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]" data-testid="queue-empty">
        Nothing is running. Ask the orchestrator for something, or start a session.
      </p>
      <div class="px-3 pt-2 flex flex-wrap gap-1.5">
        <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" (click)="ui.newSession('chat')"><app-icon name="plus" [size]="12" />Agent chat</button>
      </div>
    } @else {
      <nav class="sy-queue-scroll flex-1 min-h-0 overflow-y-auto px-2 pb-3" aria-labelledby="sy-queue-heading" data-testid="queue" syMotionReady [syMotionReset]="view()" syFlipGroup [syFlipTrigger]="groups()" [syFlipReset]="view()" [syFlipFadeNew]="false">
        @if (groups().length > 0) {
          <div class="sy-queue-band-hdr" data-testid="queue-running-section">
            <span class="sy-queue-band-title">Running</span>
          </div>
        }
        @for (p of groups(); track p.key) {
          <section class="sy-queue-project sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave" [attr.aria-labelledby]="'sy-queue-' + p.key" [attr.data-project]="view() === 'project' ? p.name : null" [attr.data-machine]="view() === 'machine' ? p.name : null">
            <div class="sy-row-inner">
            <div class="px-2 flex flex-col gap-[3px]">
              <div class="flex items-center gap-2">
                @if (machineOf(p); as m) {
                  @if (m.machine) {
                    <sy-load-avatar [machine]="m.machine" [size]="16" shape="round" />
                  }
                }
                <h3 class="m-0 fs-13.5 font-semibold text-[var(--sy-text)] truncate" [id]="'sy-queue-' + p.key">{{ p.name }}</h3>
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
              <div class="sy-queue-cats" role="group" [attr.aria-label]="p.name + ' status counts (last 24 hours)'" data-testid="project-scoreboard-strip">
                @for (cat of categories; track cat.id) {
                  @let count = p.counts[cat.id];
                  <button
                    type="button"
                    class="sy-focusable sy-queue-cat"
                    [class]="'sy-focusable sy-queue-cat sy-queue-cat-' + cat.id + (count > 0 ? ' sy-queue-cat-nonzero' : ' sy-queue-cat-zero')"
                    [attr.data-category]="cat.id"
                    [attr.aria-label]="cat.label + ': ' + count + ' in the last 24 hours'"
                    (click)="openScoreboard(p, cat.id)"
                  >
                    <span class="sy-queue-cat-label">{{ cat.label }}</span>
                    @if (count > 0) {
                      <span class="sy-queue-cat-badge font-mono-ide" [attr.data-testid]="'cat-count-' + cat.id" aria-hidden="true">{{ formatBadgeCount(count) }}</span>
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
                      class="sy-focusable sy-queue-more"
                      [attr.aria-expanded]="isExpanded(p.key)"
                      [attr.aria-controls]="'sy-queue-q-' + p.key"
                      data-testid="queued-toggle"
                      (click)="toggle(p.key)"
                    >
                      <span aria-hidden="true">{{ isExpanded(p.key) ? '▾' : '▸' }}</span>
                      <span class="truncate">{{ isExpanded(p.key) ? 'hide queued' : queued(p) }}</span>
                    </button>
                  </div>
                </li>
                @if (isExpanded(p.key)) {
                  <li class="sy-row" animate.enter="sy-row-enter" animate.leave="sy-row-leave" [id]="'sy-queue-q-' + p.key">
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

        @if (upNext().length > 0) {
          <section class="sy-queue-upnext" aria-labelledby="sy-queue-upnext-heading" data-testid="queue-up-next-section">
            <button
              type="button"
              class="sy-focusable sy-queue-upnext-toggle"
              [attr.aria-expanded]="upNextOpen()"
              aria-controls="sy-queue-upnext-list"
              data-testid="up-next-toggle"
              (click)="upNextOpen.set(!upNextOpen())"
            >
              <span aria-hidden="true">{{ upNextOpen() ? '▾' : '▸' }}</span>
              <span id="sy-queue-upnext-heading" class="sy-queue-band-title">Up next</span>
              <span class="sy-queue-upnext-count font-mono-ide" data-testid="up-next-count">{{ upNext().length }}</span>
            </button>

            @if (upNextOpen()) {
              <ul id="sy-queue-upnext-list" class="m-0 mt-1 p-0 list-none flex flex-col gap-1" data-testid="up-next-list">
                @for (item of upNext(); track item.issue_id; let idx = $index) {
                  @let placement = predictedPlacement(item);
                  @let wait = waitBadge(item);
                  <li class="sy-queue-un-item" [class.sy-queue-un-held]="item.held" [attr.data-issue-sid]="item.sid" data-testid="up-next-item">
                    <div class="sy-queue-un-top">
                      <sy-issue-id class="sy-queue-un-sid" [issue]="labeledIssue(item)" data-testid="up-next-sid" />
                      <span class="sy-queue-un-prio font-mono-ide">{{ item.priority }}</span>
                      @if (item.requeued) {
                        <span class="sy-queue-un-pill sy-queue-un-pill-muted" data-testid="up-next-requeued">re-queued</span>
                      }
                      @if (item.queue_rank && item.queue_rank > 0) {
                        <span class="sy-queue-un-pill sy-queue-un-pill-blue" data-testid="up-next-pinned">#{{ item.queue_rank }}</span>
                      }
                      <span class="sy-queue-un-title truncate" [syTooltip]="item.title" data-testid="up-next-title">{{ item.title }}</span>
                    </div>

                    <div class="sy-queue-un-meta">
                      @if (placement) {
                        <span class="sy-queue-un-placement truncate" data-testid="up-next-placement" [syTooltip]="'Predicted placement: ' + placement">{{ placement }}</span>
                      }
                      @if (wait) {
                        <span
                          class="sy-queue-un-pill"
                          [class.sy-queue-un-pill-amber]="wait.tone === 'amber'"
                          [class.sy-queue-un-pill-muted]="wait.tone === 'muted'"
                          [syTooltip]="wait.title"
                          data-testid="up-next-wait"
                        >{{ wait.label }}</span>
                      }
                    </div>

                    @if (item.steering_note) {
                      <div class="sy-queue-un-note truncate" [syTooltip]="item.steering_note" data-testid="up-next-steering-note">
                        Steer: {{ item.steering_note }}
                      </div>
                    }

                    <div class="sy-queue-un-actions">
                      <button
                        type="button"
                        class="sy-focusable sy-queue-un-btn"
                        [disabled]="queueBusy() || (idx === 0 && !!item.queue_rank)"
                        data-testid="up-next-bump"
                        (click)="bumpToTop(item)"
                      >Bump</button>
                      @if (item.held && item.hold_id) {
                        <button
                          type="button"
                          class="sy-focusable sy-queue-un-btn sy-queue-un-btn-amber"
                          [disabled]="queueBusy()"
                          data-testid="up-next-resume"
                          (click)="resumeIssue(item)"
                        >Resume</button>
                      } @else {
                        <button
                          type="button"
                          class="sy-focusable sy-queue-un-btn"
                          [disabled]="queueBusy()"
                          data-testid="up-next-hold"
                          (click)="holdIssue(item)"
                        >Hold</button>
                      }
                      <button
                        type="button"
                        class="sy-focusable sy-queue-un-btn"
                        [class.sy-queue-un-btn-active]="steeringIssueId() === item.issue_id"
                        data-testid="up-next-steer"
                        (click)="toggleSteerForm(item)"
                      >Steer</button>
                    </div>

                    @if (steeringIssueId() === item.issue_id) {
                      <form class="sy-queue-un-form" data-testid="up-next-steer-form" (submit)="saveSteer(item, $event)">
                        <div class="sy-queue-un-grid">
                          <label class="sy-queue-un-field">
                            <span>Agent</span>
                            <select
                              [value]="steerAgent()"
                              data-testid="steer-agent"
                              (change)="steerAgent.set(selectValue($event))"
                            >
                              <option value="">Policy default</option>
                              @for (ag of steerAgentOptions; track ag) {
                                <option [value]="ag">{{ ag }}</option>
                              }
                            </select>
                          </label>
                          <label class="sy-queue-un-field">
                            <span>Model</span>
                            <input
                              type="text"
                              [value]="steerModel()"
                              placeholder="Policy default"
                              data-testid="steer-model"
                              (input)="steerModel.set(inputValue($event))"
                            />
                          </label>
                          <label class="sy-queue-un-field">
                            <span>Effort</span>
                            <select
                              [value]="steerEffort()"
                              data-testid="steer-effort"
                              (change)="steerEffort.set(selectValue($event))"
                            >
                              <option value="">Default</option>
                              <option value="low">low</option>
                              <option value="medium">medium</option>
                              <option value="high">high</option>
                            </select>
                          </label>
                          <label class="sy-queue-un-field">
                            <span>OS</span>
                            <select
                              [value]="steerOS()"
                              data-testid="steer-os"
                              (change)="steerOS.set(selectValue($event))"
                            >
                              <option value="">Any</option>
                              <option value="linux">linux</option>
                              <option value="darwin">darwin</option>
                              <option value="windows">windows</option>
                            </select>
                          </label>
                        </div>
                        <label class="sy-queue-un-field">
                          <span>Machine</span>
                          <select
                            [value]="steerMachine()"
                            data-testid="steer-machine"
                            (change)="steerMachine.set(selectValue($event))"
                          >
                            <option value="">Auto</option>
                            @for (w of fleet.workers(); track w.id) {
                              <option [value]="w.name">{{ w.name }} ({{ w.os }})</option>
                            }
                          </select>
                        </label>
                        <label class="sy-queue-un-field">
                          <span>Steering note</span>
                          <input
                            type="text"
                            [value]="steerNote()"
                            placeholder="e.g. Build and test on Windows"
                            data-testid="steer-note"
                            (input)="steerNote.set(inputValue($event))"
                          />
                        </label>
                        <div class="sy-queue-un-form-actions">
                          <button type="submit" class="sy-focusable sy-queue-un-btn sy-queue-un-btn-primary" [disabled]="queueBusy()" data-testid="steer-save">Save</button>
                          <button type="button" class="sy-focusable sy-queue-un-btn" (click)="closeSteerForm()" data-testid="steer-cancel">Cancel</button>
                        </div>
                      </form>
                    }
                  </li>
                }
              </ul>
            }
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
      <div class="sy-queue-line" [class.sy-queue-active]="activeId() === l.id && !focusedSub(l.id)" [attr.data-work-item]="l.sid" [attr.data-state]="l.state" [syContextMenu]="lineMenuFor(l)">
        <button
          type="button"
          class="sy-focusable sy-queue-open"
          [attr.aria-current]="activeId() === l.id && !focusedSub(l.id) ? 'true' : null"
          [disabled]="!l.item"
          (click)="openLine(l)"
        >
          @let tip = osTip(l);
          <span class="sy-queue-os" [syTooltipTitle]="tip.title" [syTooltip]="tip.body" data-testid="live-os">
            @if (osIcon(l); as icon) {
              <app-icon [name]="icon" [size]="15" />
            } @else {
              <app-icon name="monitor" [size]="14" class="opacity-45" />
            }
            <span class="sy-sr-only">{{ tip.title }}:</span>
          </span>
          <sy-spinner [state]="l.state" [machines]="l.machines" [agent]="agentIcon(l)" [agentMark]="true" [coarse]="l.coarse" [tps]="l.tps" [detail]="spinnerDetailFor(l)" [fading]="l.doneFading" />
          <span class="flex-1 min-w-0">
            <span class="block truncate fs-12.5 text-[var(--sy-text)]" [class.italic]="l.untitled" [syTooltip]="l.title">{{ l.title }}</span>
            @if (view() === 'machine' && l.project) {
              <span class="block truncate fs-11 text-[var(--sy-text-muted)]" data-testid="live-project">{{ l.project }}</span>
            }
            <span
              class="sy-queue-now block truncate fs-11.5"
              [class.sy-queue-now-fading]="l.doneFading"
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
            class="sy-focusable sy-queue-child-toggle"
            [attr.aria-expanded]="!isChildrenCollapsed(l)"
            [attr.aria-label]="(isChildrenCollapsed(l) ? 'Expand ' : 'Collapse ') + (l.childSummary || l.children.length)"
            [syTooltip]="(isChildrenCollapsed(l) ? 'Show ' : 'Hide ') + (l.childSummary || l.children.length)"
            data-testid="children-toggle"
            (click)="toggleChildren(l.key, $event)"
          >
            <span aria-hidden="true">{{ isChildrenCollapsed(l) ? '▸' : '▾' }}</span>
            @if (isChildrenCollapsed(l)) {
              <span class="font-mono-ide">{{ l.childSummary || l.children.length }}</span>
            }
          </button>
        }
        @if (l.state === 'asking') {
          <button type="button" class="sy-focusable sy-queue-ask" data-testid="line-decisions" [attr.aria-label]="'Decisions: ' + l.title" (click)="openDecision(l)">→ Decisions</button>
        }
      </div>
      @if (l.children?.length && !isChildrenCollapsed(l)) {
        <ul class="sy-queue-children" data-testid="child-lines">
          @for (c of l.children; track c.key) {
            <li>
              <ng-container *ngTemplateOutlet="childLineTpl; context: { $implicit: c }" />
            </li>
          }
        </ul>
      }
    </ng-template>

    <ng-template #childLineTpl let-c>
      <div
        class="sy-queue-line sy-queue-child-line"
        [class.sy-queue-active]="isChildActive(c)"
        [attr.data-work-item]="c.sid"
        [attr.data-state]="c.state"
        [attr.data-node]="c.nodeId ?? null"
        [attr.data-node-kind]="c.nodeKind ?? null"
        data-testid="child-line"
        [syContextMenu]="lineMenuFor(c)"
      >
        <button
          type="button"
          class="sy-focusable sy-queue-open sy-queue-child-open"
          [attr.aria-current]="isChildActive(c) ? 'true' : null"
          [disabled]="!c.item"
          (click)="openLine(c)"
        >
          <sy-spinner [state]="c.state" [machines]="c.machines" [agent]="agentIcon(c)" [agentMark]="true" [coarse]="c.coarse" [tps]="c.tps" [size]="22" [detail]="spinnerDetailFor(c)" [fading]="c.doneFading" />
          <span class="flex-1 min-w-0">
            <span class="block truncate fs-12 text-[var(--sy-text-secondary)]" [class.italic]="c.untitled" [syTooltip]="c.title">{{ c.title }}</span>
            <span
              class="sy-queue-now block truncate fs-11"
              [class.sy-queue-now-fading]="c.doneFading"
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
            class="sy-focusable sy-queue-child-toggle"
            [attr.aria-expanded]="!isChildrenCollapsed(c)"
            [attr.aria-label]="(isChildrenCollapsed(c) ? 'Expand ' : 'Collapse ') + (c.childSummary || c.children.length)"
            data-testid="children-toggle"
            (click)="toggleChildren(c.key, $event)"
          >
            <span aria-hidden="true">{{ isChildrenCollapsed(c) ? '▸' : '▾' }}</span>
            @if (isChildrenCollapsed(c)) {
              <span class="font-mono-ide">{{ c.childSummary || c.children.length }}</span>
            }
          </button>
        }
        @if (c.state === 'asking') {
          <button type="button" class="sy-focusable sy-queue-ask" data-testid="line-decisions" [attr.aria-label]="'Decisions: ' + c.title" (click)="openDecision(c)">→ Decisions</button>
        }
      </div>
      @if (c.children?.length && !isChildrenCollapsed(c)) {
        <ul class="sy-queue-children" data-testid="child-lines">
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
    .sy-queue-scroll {
      scrollbar-gutter: stable;
    }
    .sy-queue-os {
      display: inline-flex;
      flex: none;
      align-items: center;
      justify-content: center;
      width: 16px;
      color: var(--sy-text-secondary);
    }
    .sy-queue-seg {
      display: inline-flex;
      padding: 2px;
      gap: 2px;
      border-radius: var(--sy-radius-md);
      background: rgba(255, 255, 255, 0.05);
    }
    .sy-queue-seg-btn {
      padding: 2px 8px;
      border: 0;
      border-radius: var(--sy-radius-sm);
      background: transparent;
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 11.5);
      cursor: pointer;
    }
    .sy-queue-seg-btn[aria-pressed='true'] {
      background: var(--sy-blue-soft);
      color: var(--sy-text);
    }
    .sy-queue-project {
      padding: 10px 0 6px;
      border-top: 1px solid rgba(255, 255, 255, 0.05);
    }
    .sy-queue-project:first-child {
      border-top: 0;
      padding-top: 2px;
    }
    .sy-queue-cats {
      display: grid;
      grid-template-columns: repeat(5, minmax(0, 1fr));
      gap: 4px;
      width: 100%;
      margin-top: 8px;
      margin-bottom: 2px;
    }
    .sy-queue-cat {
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
    :host-context([data-theme='light']) .sy-queue-cat {
      border-color: rgba(0, 0, 0, 0.09);
      background: rgba(0, 0, 0, 0.025);
    }
    .sy-queue-cat:hover {
      background: var(--sy-raised);
      color: var(--sy-text);
    }
    .sy-queue-cat-zero {
      opacity: 0.6;
    }
    .sy-queue-cat-zero:hover {
      opacity: 1;
    }
    .sy-queue-cat-label {
      display: block;
      min-width: 0;
      overflow: hidden;
      text-overflow: ellipsis;
      white-space: nowrap;
    }
    .sy-queue-cat-badge {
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
    .sy-queue-cat-needsYou.sy-queue-cat-nonzero {
      background: var(--sy-amber-soft);
      border-color: var(--sy-amber-border);
      color: var(--sy-amber-fg);
    }
    .sy-queue-cat-needsYou .sy-queue-cat-badge {
      background: var(--sy-amber);
      color: #1b1406;
    }
    .sy-queue-cat-active.sy-queue-cat-nonzero {
      background: var(--sy-blue-soft);
      border-color: rgba(96, 165, 250, 0.35);
      color: var(--sy-blue);
    }
    .sy-queue-cat-active .sy-queue-cat-badge {
      background: var(--sy-blue);
      color: #ffffff;
    }
    .sy-queue-cat-queued.sy-queue-cat-nonzero {
      background: var(--sy-raised);
      border-color: var(--sy-raised-strong);
      color: var(--sy-text-secondary);
    }
    .sy-queue-cat-idle.sy-queue-cat-nonzero {
      background: var(--sy-raised);
      border-color: var(--sy-raised-strong);
      color: var(--sy-text-secondary);
    }
    .sy-queue-cat-done.sy-queue-cat-nonzero {
      background: var(--sy-green-soft);
      border-color: rgba(74, 222, 128, 0.3);
      color: #a8dbb3;
    }
    .sy-queue-cat-done .sy-queue-cat-badge {
      background: var(--sy-green);
      color: #0b2413;
    }
    :host-context([data-theme='light']) .sy-queue-cat-done.sy-queue-cat-nonzero {
      color: #145328;
    }
    :host-context([data-theme='light']) .sy-queue-cat-done .sy-queue-cat-badge {
      color: #ffffff;
    }
    :host-context([data-theme='light']) .sy-queue-cat-needsYou .sy-queue-cat-badge {
      color: #ffffff;
    }
    .sy-queue-line {
      display: flex;
      align-items: center;
      border-radius: var(--sy-radius-md);
    }
    .sy-queue-line:hover,
    .sy-queue-line.sy-queue-active {
      background: rgba(255, 255, 255, 0.05);
    }
    .sy-queue-line.sy-queue-active {
      background: var(--sy-blue-soft);
    }
    .sy-queue-open {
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
    .sy-queue-open:disabled {
      cursor: default;
    }
    .sy-queue-ask {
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
    .sy-queue-ask:hover {
      background: var(--sy-amber-soft-hover);
      color: var(--sy-amber-fg-hover);
    }
    .sy-queue-more {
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
    .sy-queue-more:hover {
      background: rgba(255, 255, 255, 0.05);
    }
    .sy-queue-child-toggle {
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
    .sy-queue-child-toggle:hover {
      background: rgba(255, 255, 255, 0.07);
      color: var(--sy-text);
    }
    .sy-queue-children {
      margin: 1px 0 3px 26px;
      padding: 0 0 0 8px;
      list-style: none;
      border-left: 1px solid rgba(255, 255, 255, 0.08);
      display: flex;
      flex-direction: column;
      gap: 1px;
    }
    .sy-queue-child-open {
      gap: 8px;
      padding: 4px 8px 4px 6px;
    }
    .sy-queue-now {
      transition: opacity 550ms ease-out;
    }
    .sy-queue-now.sy-queue-now-fading {
      opacity: 0;
    }
    @media (prefers-reduced-motion: reduce) {
      .sy-queue-now {
        transition: none;
      }
    }
    .sy-queue-band-hdr {
      display: flex;
      align-items: center;
      gap: 6px;
      padding: 4px 8px 2px;
    }
    .sy-queue-band-title {
      font-size: calc(var(--sy-fs) * 10.5);
      font-weight: 600;
      text-transform: uppercase;
      letter-spacing: 0.06em;
      color: var(--sy-text-muted);
    }
    .sy-queue-upnext {
      margin-top: 8px;
      padding-top: 8px;
      border-top: 1px solid rgba(255, 255, 255, 0.07);
    }
    .sy-queue-upnext-toggle {
      display: flex;
      align-items: center;
      gap: 6px;
      width: 100%;
      padding: 4px 8px;
      border: 0;
      border-radius: var(--sy-radius-sm);
      background: transparent;
      color: var(--sy-text-muted);
      cursor: pointer;
      text-align: left;
    }
    .sy-queue-upnext-toggle:hover {
      background: rgba(255, 255, 255, 0.04);
      color: var(--sy-text);
    }
    .sy-queue-upnext-count {
      margin-left: auto;
      padding: 1px 6px;
      border-radius: 999px;
      background: rgba(255, 255, 255, 0.08);
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 10);
    }
    .sy-queue-un-item {
      display: flex;
      flex-direction: column;
      gap: 4px;
      padding: 7px 8px;
      border-radius: var(--sy-radius-md);
      border: 1px solid rgba(255, 255, 255, 0.06);
      background: rgba(255, 255, 255, 0.02);
    }
    .sy-queue-un-item.sy-queue-un-held {
      border-color: var(--sy-amber-border);
      background: rgba(245, 158, 11, 0.05);
    }
    .sy-queue-un-top {
      display: flex;
      align-items: center;
      gap: 5px;
      min-width: 0;
    }
    .sy-queue-un-sid {
      flex: none;
      font-size: calc(var(--sy-fs) * 10.5);
      color: var(--sy-text-muted);
    }
    .sy-queue-un-prio {
      flex: none;
      font-size: calc(var(--sy-fs) * 9.5);
      padding: 0 4px;
      border-radius: var(--sy-radius-sm);
      background: rgba(255, 255, 255, 0.07);
      color: var(--sy-text-secondary);
    }
    .sy-queue-un-title {
      flex: 1;
      min-width: 0;
      font-size: calc(var(--sy-fs) * 12);
      color: var(--sy-text);
    }
    .sy-queue-un-meta {
      display: flex;
      align-items: center;
      flex-wrap: wrap;
      gap: 5px;
      min-width: 0;
    }
    .sy-queue-un-placement {
      font-size: calc(var(--sy-fs) * 11);
      color: var(--sy-text-secondary);
    }
    .sy-queue-un-pill {
      display: inline-flex;
      align-items: center;
      padding: 1px 5px;
      border-radius: var(--sy-radius-sm);
      font-size: calc(var(--sy-fs) * 10);
      font-weight: 500;
      white-space: nowrap;
    }
    .sy-queue-un-pill-amber {
      background: var(--sy-amber-soft);
      color: var(--sy-amber-fg);
      box-shadow: inset 0 0 0 1px var(--sy-amber-border);
    }
    .sy-queue-un-pill-blue {
      background: var(--sy-blue-soft);
      color: var(--sy-blue);
    }
    .sy-queue-un-pill-muted {
      background: rgba(255, 255, 255, 0.07);
      color: var(--sy-text-secondary);
    }
    .sy-queue-un-note {
      font-size: calc(var(--sy-fs) * 11);
      color: var(--sy-blue);
      padding: 2px 6px;
      border-radius: var(--sy-radius-sm);
      background: var(--sy-blue-soft);
    }
    .sy-queue-un-actions {
      display: flex;
      align-items: center;
      gap: 4px;
      margin-top: 2px;
    }
    .sy-queue-un-btn {
      padding: 2px 7px;
      border: 1px solid rgba(255, 255, 255, 0.1);
      border-radius: var(--sy-radius-sm);
      background: rgba(255, 255, 255, 0.04);
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 10.5);
      cursor: pointer;
    }
    .sy-queue-un-btn:hover:not(:disabled) {
      background: rgba(255, 255, 255, 0.1);
      color: var(--sy-text);
    }
    .sy-queue-un-btn:disabled {
      opacity: 0.45;
      cursor: default;
    }
    .sy-queue-un-btn-amber {
      background: var(--sy-amber-soft);
      border-color: var(--sy-amber-border);
      color: var(--sy-amber-fg);
    }
    .sy-queue-un-btn-active,
    .sy-queue-un-btn-primary {
      background: var(--sy-blue-soft);
      border-color: rgba(96, 165, 250, 0.4);
      color: var(--sy-text);
    }
    .sy-queue-un-form {
      display: flex;
      flex-direction: column;
      gap: 6px;
      margin-top: 4px;
      padding: 7px;
      border-radius: var(--sy-radius-sm);
      background: rgba(0, 0, 0, 0.2);
      border: 1px solid rgba(255, 255, 255, 0.08);
    }
    .sy-queue-un-grid {
      display: grid;
      grid-template-columns: repeat(2, minmax(0, 1fr));
      gap: 5px;
    }
    .sy-queue-un-field {
      display: flex;
      flex-direction: column;
      gap: 2px;
      min-width: 0;
    }
    .sy-queue-un-field span {
      font-size: calc(var(--sy-fs) * 10);
      color: var(--sy-text-muted);
    }
    .sy-queue-un-field input,
    .sy-queue-un-field select {
      width: 100%;
      min-width: 0;
      padding: 3px 6px;
      border-radius: var(--sy-radius-sm);
      border: 1px solid rgba(255, 255, 255, 0.12);
      background: var(--sy-surface, rgba(15, 18, 24, 0.85));
      color: var(--sy-text);
      font-size: calc(var(--sy-fs) * 11);
    }
    .sy-queue-un-form-actions {
      display: flex;
      justify-content: flex-end;
      gap: 5px;
      margin-top: 2px;
    }
  `,
})
export class QueueRailComponent {
  readonly activeId = input('');
  readonly open = output<WorkItem>();
  readonly ui = inject(ViewUiStore);
  private readonly contextMenu = inject(ContextMenuService);

  lineMenuFor(l: StoryLine): ContextMenuProvider {
    return () => {
      const items: ContextMenuEntry[] = [
        {
          id: 'pl-open',
          label: 'Open Session',
          disabled: !l.item,
          action: () => this.openLine(l),
        },
      ];
      if (l.state === 'asking') {
        items.push({
          id: 'pl-decisions',
          label: 'Respond (Decisions)',
          icon: 'bell',
          action: () => this.openDecision(l),
        });
      }
      items.push(
        { type: 'separator' },
        {
          id: 'pl-copy-title',
          label: 'Copy Title',
          icon: 'copy',
          action: () => this.contextMenu.copyText(l.title),
        },
      );
      if (l.sid) {
        items.push({
          id: 'pl-copy-sid',
          label: 'Copy Session ID',
          icon: 'link',
          action: () => this.contextMenu.copyText(l.sid!),
        });
      }
      return items;
    };
  }
  private readonly work = inject(WorkStore);
  readonly fleet = inject(FleetStore);
  private readonly decisions = inject(DecisionsStore);
  private readonly issues = inject(IssueStore);
  private readonly control = inject(ControlStore);
  private readonly api = inject(ApiClientService);
  readonly colors = SPINNER_LABEL_COLORS;
  readonly words = SPINNER_WORDS;
  readonly categories = SCOREBOARD_CATEGORIES;

  /** Ordered "Up next" ready/re-queued issues with predicted placement (GET /api/queue). */
  readonly upNext = signal<QueueItem[]>([]);
  readonly upNextOpen = signal(true);
  readonly queueBusy = signal(false);
  readonly steeringIssueId = signal<string | null>(null);
  readonly steerAgent = signal('');
  readonly steerModel = signal('');
  readonly steerEffort = signal('');
  readonly steerOS = signal('');
  readonly steerMachine = signal('');
  readonly steerNote = signal('');
  readonly steerAgentOptions = ['claude', 'codex', 'agy', 'grok', 'copilot', 'muse'] as const;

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
      load: this.fleet.loadByWorker(),
      now,
      today: startOfToday(now),
      terminalActivity: (id) => this.work.taskActivity(id),
      stallOf: (key) => this.work.stallOf(key),
    });
  });

  /** The grouping, a per-viewer preference that survives reloads. */
  readonly view = signal<QueueView>(loadView());
  readonly views: { id: QueueView; label: string }[] = [
    { id: 'project', label: 'Project' },
    { id: 'machine', label: 'Machine' },
  ];

  /** What the rail lists: projects, or the same lines regrouped by machine. */
  readonly groups = computed<StoryGroup[]>(() =>
    this.view() === 'machine' ? buildMachineStory(this.story(), { workers: this.fleet.workersById(), load: this.fleet.loadByWorker() }) : this.story(),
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
    // Refresh the "Up next" conveyor-belt queue whenever issues, holds, or workers change.
    effect(() => {
      this.issues.issues();
      this.control.holds();
      this.fleet.workers();
      void this.refreshUpNext();
    });
  }

  async refreshUpNext(): Promise<void> {
    try {
      const res = await this.api.getQueue();
      this.upNext.set(res.items ?? []);
    } catch {
      // Keep last known queue on transient network errors.
    }
  }

  /** An Up Next item as an issue for <sy-issue-id> (the shared <ID>-<slug> label). */
  labeledIssue(item: QueueItem): LabeledIssue {
    return { sid: item.sid, slug: item.slug, external_id: item.external_id, display_id: item.display_id };
  }

  predictedPlacement(item: QueueItem): string {
    return formatPredictedPlacement(item);
  }

  waitBadge(item: QueueItem) {
    return formatWaitBadge(item);
  }

  async bumpToTop(item: QueueItem): Promise<void> {
    this.queueBusy.set(true);
    try {
      const res = await this.api.reorderQueue({ bump_issue_id: item.issue_id });
      this.upNext.set(res.items ?? []);
    } finally {
      this.queueBusy.set(false);
    }
  }

  async holdIssue(item: QueueItem): Promise<void> {
    this.queueBusy.set(true);
    try {
      await this.api.createHold({ issue_id: item.issue_id });
      await this.refreshUpNext();
    } finally {
      this.queueBusy.set(false);
    }
  }

  async resumeIssue(item: QueueItem): Promise<void> {
    if (!item.hold_id) return;
    this.queueBusy.set(true);
    try {
      await this.api.releaseHold(item.hold_id);
      await this.refreshUpNext();
    } finally {
      this.queueBusy.set(false);
    }
  }

  toggleSteerForm(item: QueueItem): void {
    if (this.steeringIssueId() === item.issue_id) {
      this.closeSteerForm();
      return;
    }
    this.steeringIssueId.set(item.issue_id);
    this.steerAgent.set(item.hints?.agent ?? '');
    this.steerModel.set(item.hints?.model ?? '');
    this.steerEffort.set(item.hints?.effort ?? '');
    this.steerOS.set(item.hints?.os ?? '');
    this.steerMachine.set(item.hints?.machine ?? '');
    this.steerNote.set(item.steering_note ?? '');
  }

  closeSteerForm(): void {
    this.steeringIssueId.set(null);
  }

  async saveSteer(item: QueueItem, event: Event): Promise<void> {
    event.preventDefault();
    this.queueBusy.set(true);
    try {
      await this.api.steerIssue(item.issue_id, {
        agent: this.steerAgent().trim(),
        model: this.steerModel().trim(),
        effort: this.steerEffort().trim(),
        os: this.steerOS().trim(),
        machine: this.steerMachine().trim(),
        steering_note: this.steerNote().trim(),
      });
      this.closeSteerForm();
      await this.refreshUpNext();
    } finally {
      this.queueBusy.set(false);
    }
  }

  inputValue(event: Event): string {
    return (event.target as HTMLInputElement | null)?.value ?? '';
  }

  selectValue(event: Event): string {
    return (event.target as HTMLSelectElement | null)?.value ?? '';
  }

  setView(v: QueueView): void {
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
    const h = m.machine?.load;
    return h == null ? 'online' : `online · ${loadLevelOf(h)} ${Math.round(h * 100)}%`;
  }

  isExpanded(key: string): boolean {
    return !!this.expanded()[key];
  }

  toggle(key: string): void {
    this.expanded.update((m) => ({ ...m, [key]: !m[key] }));
  }

  /** Whether a row's children are hidden: toggled by the user, from its default (a group of servers starts collapsed). */
  isChildrenCollapsed(l: StoryLine): boolean {
    return !!this.collapsedChildren()[l.key] !== !!l.collapsedByDefault;
  }

  toggleChildren(key: string, event: Event): void {
    event.stopPropagation();
    this.collapsedChildren.update((m) => ({ ...m, [key]: !m[key] }));
  }

  /**
   * Spinner detail for a row: when its real child sessions are collapsed, merge any
   * active non-subagent child sessions into the orbiting dots so hidden child activity
   * stays visible (sub-agent jobs are already reflected in `l.detail.subs`).
   */
  spinnerDetailFor(l: StoryLine): SpinnerDetail | null {
    const base = l.detail;
    if (!l.children?.length || !this.isChildrenCollapsed(l)) return base;
    const childDots: SubagentState[] = [];
    for (const c of l.children) {
      if (c.nodeId) continue;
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

  focusedSub(sessionId: string): string | null {
    return this.ui.focusedSubagent()[sessionId] ?? null;
  }

  isChildActive(c: StoryLine): boolean {
    if (this.activeId() !== c.id) return false;
    if (c.nodeId) return this.focusedSub(c.id) === c.nodeId;
    return !this.focusedSub(c.id);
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
    if (l.item) {
      this.ui.focusSubagent(l.id, l.nodeKind === 'subagent' || l.nodeKind === 'agent' ? (l.nodeId ?? null) : null);
      this.open.emit(l.item);
    }
  }

  openDecision(l: StoryLine): void {
    const e = this.decisions.entryFor(l.id);
    if (e) this.decisions.open(e.key);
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
      const e = this.decisions.entryFor(it.id);
      if (e) {
        this.decisions.open(e.key);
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
    const h = w && w.status === 'online' ? this.fleet.loadByWorker()[w.id] : undefined;
    const active = w ? (this.slotsByWorker().get(w.id) ?? w.active_tasks ?? 0) : 0;
    return formatMachineOsTooltip(w, h, l.agent, active);
  }

  /** The agent's own mark (agent-marks), or the shell icon for a terminal. */
  agentIcon(l: StoryLine): string {
    return AGENT_MARKS[l.agent] ? l.agent : 'shell';
  }
}
