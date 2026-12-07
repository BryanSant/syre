import { ChangeDetectionStrategy, Component, DestroyRef, ElementRef, afterNextRender, afterRenderEffect, computed, effect, inject, signal, untracked, viewChild, Injector } from '@angular/core';
import { routeSid } from '../../core/routing/sid-links';
import { toSignal } from '@angular/core/rxjs-interop';
import { ActivatedRoute, Router, RouterLink } from '@angular/router';
import { map } from 'rxjs';
import { WorkItem } from '../../core/state/work-logic';
import { FleetStore } from '../../core/state/fleet.store';
import { WorkStore } from '../../core/state/work.store';
import { OrchestratorStore } from '../../core/state/orchestrator.store';
import { CapacityBarComponent, formatGB } from '../../shared/capacity-bar.component';
import { ChatViewComponent } from '../../features/chat/chat-view.component';
import { ReloginService } from '../../features/chat/relogin.service';
import { XtermPaneComponent } from '../../features/terminal/xterm-pane.component';
import { HotkeyService } from '../../layout/hotkey.service';
import { IconComponent } from '../../shared/icon.component';
import { SyMotionReadyDirective } from '../../shared/motion/motion-ready.directive';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { ContextMenuDirective } from '../../shared/context-menu/context-menu.directive';
import { ContextMenuEntry, ContextMenuProvider } from '../../shared/context-menu/context-menu.models';
import { ContextMenuService } from '../../shared/context-menu/context-menu.service';
import { ModalDialogComponent } from '../../shared/modal-dialog.component';
import { ApiClientService } from '../../core/services/api-client.service';
import { MIN_MAIN_WIDTH, VIEW_PANELS, ViewUiStore, fitSidePanels } from '../view-ui.store';
import { PaneSashComponent } from '../pane-sash.component';
import { WorkTabsStore } from './work-tabs.store';
import { FileViewerComponent } from '../../shared/file-viewer/file-viewer.component';
import { FileViewRequest } from '../../shared/file-viewer/file-view-model';
import { pathParts } from '../../shared/file-path/path-display';
import { PathRootsStore } from '../../core/state/path-roots.store';
import { FirstRunComponent } from './first-run.component';
import { QueueRailComponent } from './queue-rail.component';
import { DecisionsRailComponent } from './decisions-rail.component';
import { SessionTabComponent } from './session-tab.component';
import { TerminalTabComponent } from './terminal-tab.component';
import { disambiguateTabLabels, sessionFullTitle, sessionTabLabel, sessionTabTooltip } from './work-tab-labels';
import { DisplayIdPipe } from '../../shared/display-id.pipe';

export const ORCHESTRATOR = 'orchestrator';
const LOGIN_TAB_PREFIX = 'login:';

export function loginTabId(ptyId: string): string {
  return `${LOGIN_TAB_PREFIX}${ptyId}`;
}

function isLoginTabId(id: string): boolean {
  return id.startsWith(LOGIN_TAB_PREFIX);
}

function loginPtyIdFromTab(id: string): string {
  return id.slice(LOGIN_TAB_PREFIX.length);
}

/**
 * 1 Work, the desktop default: chatting with the orchestrator is the main job. Queue
 * on the left, the conversation tabs in the centre (the orchestrator pinned, any
 * agent session as another tab), the unified Decisions rail on the right, the fleet/quota
 * strip at the bottom. The header's layout buttons hide either side panel. On a fresh hub the orchestrator tab is the welcome.
 */
@Component({
  selector: 'sy-work-view',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [DisplayIdPipe, RouterLink, CapacityBarComponent,
    ChatViewComponent,
    QueueRailComponent,
    DecisionsRailComponent,
    SessionTabComponent,
    TerminalTabComponent,
    FirstRunComponent,
    IconComponent,
    TooltipDirective,
    ModalDialogComponent,
    FileViewerComponent,
    XtermPaneComponent,
    ContextMenuDirective,
    PaneSashComponent,
    SyMotionReadyDirective,
  ],
  host: { class: 'flex flex-col h-full min-h-0' },
  template: `
    <div #splitRow class="flex flex-1 min-h-0">
      @if (ui.panelOpen('work', 'left')) {
        <aside
          class="relative hidden lg:flex flex-col shrink-0 bg-[var(--sy-bg-chrome)] border-r border-[var(--sy-hairline)]"
          [style.width.px]="leftWidth()"
          aria-label="Work Queue"
        >
          <sy-queue-rail class="flex-1" [activeId]="activeId() === orchestrator ? orch.activeSessionId() : activeId()" (open)="openItem($event)" />
        </aside>
      }

      <main class="flex-1 min-w-0 flex flex-col overflow-hidden" aria-label="Conversations">
        <div #tabStrip class="flex items-end shrink-0 border-b border-[var(--sy-hairline)]" data-testid="work-tabs" (keydown)="onTabKey($event)">
          <!-- Orchestrator is pinned on the left and never scrolls off-screen. The tablist owns
               Orchestrator as its first DOM child and the scrollable tabs via aria-owns (axe
               aria-required-children / aria-required-parent), keeping scroll buttons, close
               buttons, and New session outside the tablist. -->
          <div #pinnedOrchestrator class="flex items-end shrink-0 pl-3 pt-2 pr-0.5" role="tablist" aria-label="Conversations" [attr.aria-owns]="scrollableTabIds()">
            @let exec = orchestratorTab();
            <div class="flex items-center" data-tab="orchestrator" [syContextMenu]="tabMenuFor(exec)">
              <button
                type="button"
                role="tab"
                class="sy-work-tab sy-work-tab-orchestrator"
                [id]="'sy-ctab-' + exec.id"
                [attr.aria-selected]="activeId() === exec.id"
                [attr.aria-controls]="'sy-cpanel-' + exec.id"
                [tabindex]="activeId() === exec.id ? 0 : -1"
                [syTooltip]="exec.tooltip"
                syTooltipPlacement="bottom"
                (click)="select(exec.id)"
              >
                <img src="crown.svg" alt="" draggable="false" aria-hidden="true" class="sy-work-tab-crown shrink-0" />
                <span class="max-w-[320px] truncate">{{ exec.label }}</span>
              </button>
            </div>
          </div>
          @if (tabsOverflow()) {
            <button type="button" class="sy-icon-btn sy-tab-scroll" [class.invisible]="!canScrollTabsLeft()"
                    aria-label="Scroll tabs left" (click)="scrollTabs(-1)">
              <app-icon name="chevron-right" [size]="14" class="rotate-180" />
            </button>
          }
          <div #tabViewport class="sy-tab-viewport flex-1 min-w-0" (scroll)="updateTabOverflow()">
            <div class="flex items-end w-max gap-0.5 pr-3 pt-2" #tabTrack syMotionReady>
              @for (t of scrollableTabs(); track t.id) {
                <div class="sy-tab-slot shrink-0" animate.enter="sy-tab-enter" animate.leave="sy-tab-leave">
                  <div class="sy-tab-inner relative flex items-center" [attr.data-tab]="t.loginPtyId ? 'login-' + t.loginPtyId : t.file ? 'file-' + t.id : t.sid" [syContextMenu]="tabMenuFor(t)">
                    @if (renamingTabId() === t.id) {
                      <div
                        class="sy-work-tab sy-work-tab-renaming"
                        [attr.data-selected]="activeId() === t.id"
                      >
                        <app-icon [name]="t.icon" [size]="13" />
                        <input
                          type="text"
                          class="sy-tab-rename-input"
                          [id]="'sy-ctab-rename-' + t.id"
                          data-testid="tab-rename-input"
                          aria-label="Rename tab"
                          [style.width.ch]="renameInputWidthCh()"
                          [value]="renameDraft()"
                          (input)="renameDraft.set($any($event.target).value)"
                          (keydown)="onTabRenameKey($event)"
                          (blur)="commitTabRename()"
                          (click)="$event.stopPropagation()"
                        />
                      </div>
                    } @else {
                      <button
                        type="button"
                        role="tab"
                        class="sy-work-tab sy-work-tab-closable"
                        [id]="'sy-ctab-' + t.id"
                        [attr.aria-selected]="activeId() === t.id"
                        [attr.aria-controls]="'sy-cpanel-' + t.id"
                        [tabindex]="activeId() === t.id ? 0 : -1"
                        [syTooltip]="t.tooltip"
                        syTooltipPlacement="bottom"
                        (click)="select(t.id)"
                        (dblclick)="t.canRename && startTabRename(t.id)"
                      >
                        <app-icon [name]="t.icon" [size]="13" />
                        @if (t.file) {
                          <span class="max-w-[220px] truncate font-mono-ide">{{ t.label }}</span>
                        } @else {
                          <span class="max-w-[320px] truncate" [class.italic]="t.untitled">{{ t.label }}</span>
                        }
                        @if (t.attention) {
                          <span class="h-1.5 w-1.5 rounded-full bg-[var(--sy-amber)]" aria-hidden="true"></span>
                          <span class="sy-sr-only">(waiting for you)</span>
                        }
                      </button>
                      <button
                        type="button"
                        class="sy-icon-btn sy-tab-close absolute right-1 top-1/2 -translate-y-1/2"
                        tabindex="-1"
                        [attr.aria-label]="'Close ' + t.label"
                        [attr.data-testid]="'close-tab-' + (t.loginPtyId ? 'login-' + t.loginPtyId : t.file ? 'file-' + t.id : t.sid)"
                        (click)="close(t.id)"
                      >
                        <app-icon name="close" [size]="11" />
                      </button>
                    }
                  </div>
                </div>
              }
              <div class="shrink-0">
                <button type="button" class="sy-icon-btn mb-1 ml-1" aria-label="New agent chat" syTooltip="New agent chat" data-testid="work-new" (click)="ui.newSession('chat')">
                  <app-icon name="plus" [size]="14" />
                </button>
              </div>
            </div>
          </div>
          @if (tabsOverflow()) {
            <button type="button" class="sy-icon-btn sy-tab-scroll" [class.invisible]="!canScrollTabsRight()"
                    aria-label="Scroll tabs right" (click)="scrollTabs(1)">
              <app-icon name="chevron-right" [size]="14" />
            </button>
          }
          @if (fleetCap(); as cap) {
            @if (cap.ram_total_mb > 0 || cap.active_sessions > 0) {
              <a
                routerLink="/fleet"
                class="hidden sm:inline-flex items-center gap-2 shrink-0 px-2.5 py-1 mr-2 mb-1 rounded-full bg-[var(--sy-surface-2)] border border-[var(--sy-hairline)] fs-11 text-[var(--sy-text-secondary)] no-underline hover:text-[var(--sy-text)]"
                [syTooltip]="cap.bottleneck !== 'none' && cap.bottleneck_summary ? 'Fleet constrained: ' + cap.bottleneck_summary : 'Fleet capacity: ' + formatGB(cap.ram_allocatable_free_mb) + ' / ' + formatGB(cap.ram_total_mb) + ' free'"
                data-testid="work-fleet-capacity"
              >
                <span class="font-mono-ide">{{ cap.active_sessions }} active · ~{{ cap.admittable_now }} free</span>
                @if (cap.ram_total_mb > 0) {
                  <sy-capacity-bar
                    class="w-[48px]"
                    [compact]="true"
                    [totalMB]="cap.ram_total_mb"
                    [usedMB]="cap.ram_used_mb"
                    [syreMB]="cap.ram_syre_mb"
                    [reservedMB]="cap.ram_reserved_mb"
                    [freeMB]="cap.ram_allocatable_free_mb"
                    [tone]="cap.bottleneck === 'ram' || cap.bottleneck === 'cooldown' ? 'danger' : cap.bottleneck !== 'none' ? 'warn' : 'normal'"
                  />
                }
              </a>
            }
          }
        </div>

        <div class="flex-1 min-h-0 relative">
          <!-- The orchestrator stays mounted (its draft, scroll and stream survive tab switches). -->
          <div role="tabpanel" [id]="'sy-cpanel-' + orchestrator" [attr.aria-labelledby]="'sy-ctab-' + orchestrator" class="absolute inset-0" [class.hidden]="activeId() !== orchestrator">
            @if (showWelcome()) {
              <sy-first-run (start)="startChatting($event)" />
            } @else {
              <app-chat-view [allowRename]="false" />
            }
          </div>
          @if (activeHandover(); as h) {
            <div role="tabpanel" [id]="'sy-cpanel-' + loginTabId(h.ptyId)" [attr.aria-labelledby]="'sy-ctab-' + loginTabId(h.ptyId)" class="absolute inset-0 flex flex-col" data-testid="login-handover-tab">
              <div class="flex flex-wrap items-center gap-x-3 gap-y-1.5 px-4 py-2 shrink-0 bg-[var(--sy-bg-chrome)] border-b border-[var(--sy-hairline)] fs-12.5">
                <app-icon name="key" [size]="14" class="text-[var(--sy-amber)] shrink-0" />
                <span class="font-medium text-[var(--sy-text)]">Sign in · {{ h.label }}</span>
                <span class="fs-12 text-[var(--sy-text-secondary)] flex-1 min-w-0 truncate">Finish signing in below; this terminal closes once the account is signed in.</span>
                <button type="button" class="sy-btn sy-btn-sm" data-testid="login-handover-cancel" (click)="close(loginTabId(h.ptyId))">Cancel</button>
              </div>
              <div class="flex-1 min-h-0">
                @defer (on immediate) {
                  <app-xterm-pane class="block h-full" [taskId]="h.ptyId" [workerId]="h.workerId" [visible]="true" [embedded]="true" />
                } @placeholder {
                  <div class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]" role="status">Loading terminal…</div>
                }
              </div>
            </div>
          } @else if (loginParam()) {
            <div class="absolute inset-0 flex flex-col items-center justify-center gap-3 fs-13 text-[var(--sy-text-secondary)]" role="status" data-testid="work-login-closed">
              <span>That sign-in terminal has closed.</span>
              <button type="button" class="sy-btn sy-btn-soft" (click)="select(orchestrator)">Back to the orchestrator</button>
            </div>
          } @else if (activeFile(); as f) {
            <div role="tabpanel" [id]="'sy-cpanel-' + f.key" [attr.aria-labelledby]="'sy-ctab-' + f.key" class="absolute inset-0 flex">
              <sy-file-viewer class="flex-1" [req]="f.req" [docked]="true" data-testid="file-viewer-tab" />
            </div>
          } @else if (fileParam()) {
            <div class="absolute inset-0 flex flex-col items-center justify-center gap-3 fs-13 text-[var(--sy-text-secondary)]" role="status" data-testid="work-file-closed">
              <span>That file tab has been closed.</span>
              <button type="button" class="sy-btn sy-btn-soft" (click)="select(orchestrator)">Back to the orchestrator</button>
            </div>
          } @else if (activeItem(); as it) {
            @for (tab of [it]; track tab.id) {
              <div role="tabpanel" [id]="'sy-cpanel-' + tab.id" [attr.aria-labelledby]="'sy-ctab-' + tab.id" class="absolute inset-0">
                @if (tab.sessionKind === 'terminal') {
                  @if (tab.live) {
                    <sy-terminal-tab [item]="tab" (closeTab)="close(tab.id)" />
                  }
                } @else {
                  <sy-session-tab [item]="tab" (requestRename)="startTabRename(tab.id)" />
                }
              </div>
            }
          } @else if (loadingSid()) {
            <div class="absolute inset-0 flex flex-col items-center justify-center gap-2 fs-13 text-[var(--sy-text-secondary)]" role="status" data-testid="work-loading-sid">
              <span>Loading session {{ loadingSid() | displayId }}…</span>
            </div>
          } @else if (missingSid()) {
            <div class="absolute inset-0 flex flex-col items-center justify-center gap-3 fs-13 text-[var(--sy-text-secondary)]" role="status" data-testid="work-not-found">
              <span>No session {{ missingSid() | displayId }} here (it may have been removed).</span>
              <button type="button" class="sy-btn sy-btn-soft" (click)="select(orchestrator)">Back to the orchestrator</button>
            </div>
          }
        </div>
      </main>

      @if (ui.panelOpen('work', 'right')) {
        <aside
          class="relative hidden md:flex flex-col shrink-0 bg-[var(--sy-bg-chrome)] border-l border-[var(--sy-hairline)]"
          [style.width.px]="rightWidth()"
          aria-label="Decisions"
        >
          <sy-pane-sash
            side="right"
            label="Decisions"
            [width]="rightWidth()"
            [minWidth]="rightBounds().minWidth"
            [maxWidth]="rightMaxWidth()"
            (resize)="ui.setPanelWidth('work', 'right', $event, false)"
            (resizeEnd)="ui.persistPanelWidths()"
            (reset)="ui.resetPanelWidth('work', 'right')"
          />
          <sy-decisions-rail class="flex-1" />
        </aside>
      }
    </div>
    @if (confirmClose(); as c) {
      <app-modal-dialog labelledBy="close-terminal-title" describedBy="close-terminal-text" panelClass="w-full max-w-sm rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 space-y-3" (close)="confirmClose.set(null)">
        <h3 id="close-terminal-title" class="m-0 fs-14 font-semibold text-[var(--sy-text)]">Terminate this shell?</h3>
        <p id="close-terminal-text" class="m-0 fs-12.5 text-[var(--sy-text-secondary)]" data-testid="close-terminal-command"><code class="font-mono-ide text-[var(--sy-text)]">{{ c.command }}</code> is still running. Closing the terminal stops it and its shell.</p>
        <div class="flex justify-end gap-2">
          <button type="button" class="sy-btn sy-btn-sm" data-testid="close-terminal-cancel" (click)="confirmClose.set(null)">Cancel</button>
          <button type="button" class="sy-btn sy-btn-sm sy-btn-danger" data-testid="close-terminal-confirm" (click)="terminate(c.id)">Terminate</button>
        </div>
      </app-modal-dialog>
    }
  `,
  styles: `
    .sy-tab-viewport {
      overflow-x: auto;
      overflow-y: hidden;
      scrollbar-width: none;
    }
    .sy-tab-viewport::-webkit-scrollbar {
      display: none;
    }
    .sy-tab-scroll {
      flex: none;
      margin-bottom: 0.25rem;
    }
    .sy-work-tab {
      display: flex;
      align-items: center;
      gap: 6px;
      height: max(34px, var(--sy-hit));
      padding: 0 12px;
      border: 0;
      border-radius: var(--sy-radius-md) var(--sy-radius-md) 0 0;
      background: transparent;
      color: var(--sy-text-secondary);
      font-size: calc(var(--sy-fs) * 12.5);
      font-weight: 500;
      white-space: nowrap;
      cursor: pointer;
    }
    /* Room on the right for the close button that sits over it (a sibling: see above). */
    .sy-work-tab.sy-work-tab-closable {
      padding-right: max(2rem, calc(var(--sy-hit) + 0.25rem));
    }
    .sy-work-tab.sy-work-tab-renaming {
      padding-right: 8px;
      cursor: text;
    }
    .sy-tab-rename-input {
      min-width: 96px;
      max-width: 240px;
      height: 22px;
      padding: 0 6px;
      border: 1px solid var(--sy-accent-tab);
      border-radius: var(--sy-radius-sm);
      background: var(--sy-surface-0);
      color: var(--sy-text);
      font: inherit;
      outline: none;
    }
    .sy-tab-close.sy-icon-btn {
      width: max(1.5rem, var(--sy-hit));
      height: max(1.5rem, var(--sy-hit));
      border-radius: var(--sy-radius-sm);
    }
    .sy-work-tab:hover {
      color: var(--sy-text);
      background: var(--sy-raised);
    }
    .sy-work-tab[aria-selected='true'],
    .sy-work-tab.sy-work-tab-renaming[data-selected='true'] {
      color: var(--sy-text);
      background: var(--sy-surface-1);
      box-shadow: inset 0 -2px 0 var(--sy-accent-tab);
    }
    .sy-work-tab:focus-visible {
      outline: none;
      background-color: var(--sy-focus-bg);
    }
    .sy-work-tab-orchestrator {
      background: var(--sy-orchestrator-tab-bg);
    }
    .sy-work-tab-orchestrator:hover {
      background: var(--sy-orchestrator-tab-bg-hover);
    }
    .sy-work-tab-orchestrator[aria-selected='true'] {
      background: var(--sy-orchestrator-tab-bg-active);
      box-shadow: inset 0 -2px 0 var(--sy-orchestrator-tab-accent);
    }
    .sy-work-tab-orchestrator:focus-visible {
      background-color: var(--sy-orchestrator-tab-bg-focus);
    }
    .sy-work-tab-crown {
      height: calc(var(--sy-fs) * 13);
      width: auto;
      opacity: 0.72;
    }
    .sy-work-tab:hover .sy-work-tab-crown,
    .sy-work-tab[aria-selected='true'] .sy-work-tab-crown {
      opacity: 1;
    }
    :host-context([data-theme='light']) .sy-work-tab-crown {
      filter: invert(1);
    }
  `,
})
export class WorkViewComponent {
  readonly orchestrator = ORCHESTRATOR;
  readonly loginTabId = loginTabId;
  readonly ui = inject(ViewUiStore);
  private readonly work = inject(WorkStore);
  private readonly fleet = inject(FleetStore);
  private readonly api = inject(ApiClientService);
  readonly fleetCap = computed(() => this.fleet.fleetCapacity());
  readonly formatGB = formatGB;
  private readonly orch = inject(OrchestratorStore);
  private readonly tabStore = inject(WorkTabsStore);
  private readonly rootsStore = inject(PathRootsStore);
  private readonly relogin = inject(ReloginService);
  private readonly router = inject(Router);
  private readonly contextMenu = inject(ContextMenuService);

  /** Tab currently being renamed in place on the tab strip, or null. */
  readonly renamingTabId = signal<string | null>(null);
  readonly renameDraft = signal('');
  readonly renameInputWidthCh = computed(() => Math.min(34, Math.max(12, this.renameDraft().length + 2)));
  private renameHandled = false;

  tabMenuFor(t: { id: string; label: string; sid?: string; canRename?: boolean }): ContextMenuProvider {
    return () => {
      const items: ContextMenuEntry[] = [];
      if (t.canRename) {
        items.push({
          id: 'tab-rename',
          label: 'Rename',
          icon: 'edit',
          action: () => this.startTabRename(t.id),
        });
      }
      if (t.id !== ORCHESTRATOR) {
        items.push({
          id: 'tab-close',
          label: 'Close Tab',
          icon: 'close',
          action: () => this.close(t.id),
        });
      }
      const otherClosable = this.tabs().filter((other) => other.id !== ORCHESTRATOR && other.id !== t.id);
      if (otherClosable.length > 0) {
        items.push({
          id: 'tab-close-others',
          label: 'Close Other Tabs',
          action: () => {
            for (const other of otherClosable) this.close(other.id);
          },
        });
      }
      items.push(
        { type: 'separator' },
        {
          id: 'tab-copy-title',
          label: 'Copy Title',
          icon: 'copy',
          action: () => this.contextMenu.copyText(t.label),
        },
      );
      if (t.sid) {
        items.push({
          id: 'tab-copy-sid',
          label: 'Copy Session ID',
          icon: 'link',
          action: () => this.contextMenu.copyText(t.sid!),
        });
      }
      return items;
    };
  }
  private readonly injector = inject(Injector);
  private readonly chatView = viewChild(ChatViewComponent);
  private readonly sessionTab = viewChild(SessionTabComponent);
  /** True when the current tab switch came from arrow-keying along the tablist (keep focus on the tab). */
  private keepTabFocus = false;

  private readonly route = inject(ActivatedRoute);
  readonly sid = toSignal(this.route.paramMap.pipe(map((p) => routeSid(p.get('sid') ?? ''))), { initialValue: '' });
  /** A docked file viewer's key (/work?file=<key>, SYR-48ZVG). */
  readonly fileParam = toSignal(this.route.queryParamMap.pipe(map((p) => p.get('file') ?? '')), { initialValue: '' });
  readonly activeFile = computed(() => {
    const key = this.fileParam();
    const req = key ? this.tabStore.file(key) : null;
    return req ? { key, req } : null;
  });
  /** A live login handover PTY id (/work?login=<ptyId>, SYR-0SQ9T). */
  readonly loginParam = toSignal(this.route.queryParamMap.pipe(map((p) => p.get('login') ?? '')), { initialValue: '' });
  readonly activeHandover = computed(() => {
    const id = this.loginParam();
    return id ? (this.relogin.handover(id) ?? null) : null;
  });
  /** The welcome stays up after "Add this machine" until the user starts chatting. */
  private readonly welcomeDismissed = signal(false);
  private readonly sawFirstRun = signal(false);
  readonly showWelcome = computed(() => this.ui.firstRun() || (this.sawFirstRun() && !this.welcomeDismissed()));

  readonly activeItem = computed<WorkItem | null>(() => {
    const sid = this.sid();
    const it = sid ? (this.work.bySid(sid) ?? null) : null;
    return it?.chat?.fleet_tools ? null : it;
  });
  /** An orchestrator chat sid (not in WorkStore, which only lists agent sessions). */
  readonly orchestratorChat = computed(() => {
    const sid = this.sid();
    if (!sid || this.activeItem()) return null;
    return this.orch.sessions().find((s) => s.sid === sid || s.id === sid) ?? null;
  });
  readonly activeId = computed(() => {
    if (this.activeHandover()) return loginTabId(this.activeHandover()!.ptyId);
    if (this.loginParam()) return '';
    if (this.activeFile()) return this.activeFile()!.key;
    if (this.fileParam()) return '';
    if (this.activeItem()) return this.activeItem()!.id;
    if (this.orchestratorChat()) return ORCHESTRATOR;
    return this.sid() ? '' : ORCHESTRATOR;
  });
  readonly loadingSid = computed(() => (this.sid() && !this.activeItem() && !this.orchestratorChat() && !this.ui.workLoaded() ? this.sid() : ''));
  readonly missingSid = computed(() => (this.sid() && !this.activeItem() && !this.orchestratorChat() && this.ui.workLoaded() ? this.sid() : ''));

  readonly tabs = computed(() => {
    const byId = this.work.byId();
    const out: Array<{
      id: string;
      sid: string;
      label: string;
      untitled?: boolean;
      fullTitle?: string;
      tooltip?: string;
      icon: string;
      attention: boolean;
      canRename?: boolean;
      file?: FileViewRequest;
      loginPtyId?: string;
    }> = [{ id: ORCHESTRATOR, sid: '', label: 'Orchestrator', icon: 'orchestrator', attention: false, canRename: false }];
    for (const t of this.tabStore.tabs()) {
      if (t.kind === 'file') {
        // Basename only. Roots resolve a relative path so the tooltip is absolute (SYR-0FSFF).
        const parts = pathParts(t.req.path, this.rootsStore.peek(t.req.source));
        out.push({
          id: t.key,
          sid: '',
          label: parts.name,
          tooltip: parts.absolute,
          icon: t.req.mode === 'diff' ? 'file-edit' : 'file',
          attention: false,
          canRename: false,
          file: t.req,
        });
        continue;
      }
      const id = t.id;
      const it = byId[id];
      if (!it || (it.sessionKind === 'terminal' && !it.live)) continue;
      out.push({
        id,
        sid: it.sid,
        label: sessionTabLabel(it),
        untitled: it.untitled,
        fullTitle: it.chat?.title || sessionFullTitle(it),
        tooltip: sessionTabTooltip(it),
        icon: it.sessionKind === 'terminal' ? 'shell' : it.agent,
        attention: it.control === 'ASKING',
        canRename: it.kind === 'chat' && !it.observed && !it.chat?.fleet_tools,
      });
    }
    for (const h of this.relogin.handovers()) {
      out.push({
        id: loginTabId(h.ptyId),
        sid: '',
        label: `Sign in · ${h.label}`,
        icon: 'shell',
        attention: false,
        loginPtyId: h.ptyId,
      });
    }
    return disambiguateTabLabels(out);
  });

  readonly orchestratorTab = computed(() => this.tabs()[0]);
  readonly scrollableTabs = computed(() => this.tabs().slice(1));
  readonly scrollableTabIds = computed(() => {
    const renaming = this.renamingTabId();
    const ids = this.scrollableTabs()
      .filter((t) => t.id !== renaming)
      .map((t) => 'sy-ctab-' + t.id);
    return ids.length ? ids.join(' ') : null;
  });

  readonly leftSpec = VIEW_PANELS['work'].left!;
  readonly rightSpec = VIEW_PANELS['work'].right!;
  readonly leftBounds = computed(() => this.ui.panelBounds('work', 'left') ?? this.leftSpec);
  readonly rightBounds = computed(() => this.ui.panelBounds('work', 'right') ?? this.rightSpec);
  private readonly splitRow = viewChild.required<ElementRef<HTMLElement>>('splitRow');
  private readonly containerWidth = signal(0);
  private readonly leftAtBreakpoint = signal(true);
  private readonly rightAtBreakpoint = signal(true);

  private readonly fittedPanels = computed(() => {
    const leftOn = this.ui.panelOpen('work', 'left') && this.leftAtBreakpoint();
    const rightOn = this.ui.panelOpen('work', 'right') && this.rightAtBreakpoint();
    const lb = this.leftBounds();
    const rb = this.rightBounds();
    return fitSidePanels(
      this.containerWidth(),
      leftOn ? { preferred: this.ui.panelWidth('work', 'left'), min: lb.minWidth, max: lb.maxWidth } : null,
      rightOn ? { preferred: this.ui.panelWidth('work', 'right'), min: rb.minWidth, max: rb.maxWidth } : null,
    );
  });
  readonly leftWidth = computed(() => this.fittedPanels().left || this.ui.panelWidth('work', 'left'));
  readonly rightWidth = computed(() => this.fittedPanels().right || this.ui.panelWidth('work', 'right'));
  readonly rightMaxWidth = computed(() => {
    const cw = this.containerWidth();
    const rb = this.rightBounds();
    if (cw <= 0) return rb.maxWidth;
    const other = this.ui.panelOpen('work', 'left') && this.leftAtBreakpoint() ? this.leftWidth() : 0;
    return Math.max(rb.minWidth, Math.min(rb.maxWidth, Math.floor(cw - other - MIN_MAIN_WIDTH)));
  });

  private readonly tabStrip = viewChild.required<ElementRef<HTMLElement>>('tabStrip');
  private readonly pinnedOrchestrator = viewChild.required<ElementRef<HTMLElement>>('pinnedOrchestrator');
  private readonly tabViewport = viewChild.required<ElementRef<HTMLElement>>('tabViewport');
  private readonly tabTrack = viewChild.required<ElementRef<HTMLElement>>('tabTrack');
  readonly tabsOverflow = signal(false);
  readonly canScrollTabsLeft = signal(false);
  readonly canScrollTabsRight = signal(false);

  updateTabOverflow(): void {
    const viewport = this.tabViewport().nativeElement;
    const track = this.tabTrack().nativeElement;
    // The tabs' room: the viewport takes what the pinned tab and the rest of the row (the
    // fleet capacity pill) leave, plus the scroll arrows' width while they show.
    let arrows = 0;
    for (const b of Array.from(this.tabStrip().nativeElement.querySelectorAll<HTMLElement>(':scope > .sy-tab-scroll'))) {
      arrows += b.offsetWidth;
    }
    const available = viewport.clientWidth + arrows;
    this.tabsOverflow.set(track.offsetWidth > available);
    this.canScrollTabsLeft.set(viewport.scrollLeft > 0.5);
    this.canScrollTabsRight.set(viewport.scrollWidth - viewport.clientWidth - viewport.scrollLeft > 0.5);
  }

  scrollTabs(direction: -1 | 1): void {
    const viewport = this.tabViewport().nativeElement;
    viewport.scrollLeft += direction * Math.max(1, viewport.clientWidth * 0.8);
  }

  constructor() {
    const destroyRef = inject(DestroyRef);
    afterNextRender(() => {
      const row = this.splitRow().nativeElement;
      const win = row.ownerDocument.defaultView;
      const measure = () => {
        this.containerWidth.set(row.clientWidth);
        if (win?.matchMedia) {
          this.leftAtBreakpoint.set(win.matchMedia('(min-width: 1024px)').matches);
          this.rightAtBreakpoint.set(win.matchMedia('(min-width: 768px)').matches);
        }
      };
      measure();
      this.updateTabOverflow();
      if (typeof ResizeObserver === 'undefined') return;
      const observer = new ResizeObserver(() => {
        measure();
        this.updateTabOverflow();
      });
      observer.observe(row);
      observer.observe(this.tabStrip().nativeElement);
      observer.observe(this.pinnedOrchestrator().nativeElement);
      observer.observe(this.tabViewport().nativeElement);
      observer.observe(this.tabTrack().nativeElement);
      destroyRef.onDestroy(() => observer.disconnect());
    });

    let revealedTab: HTMLElement | null = null;
    let hadOverflow = false;
    afterRenderEffect(() => {
      this.tabs(); // A routed tab can be added after its ID becomes active.
      const overflow = this.tabsOverflow();
      const viewport = this.tabViewport().nativeElement;
      const tab = viewport.ownerDocument.getElementById('sy-ctab-' + this.activeId());
      if (tab && viewport.contains(tab) && (tab !== revealedTab || overflow !== hadOverflow)) {
        const viewportBounds = viewport.getBoundingClientRect();
        const tabBounds = tab.getBoundingClientRect();
        if (tabBounds.left < viewportBounds.left || tabBounds.width > viewportBounds.width) {
          viewport.scrollLeft += tabBounds.left - viewportBounds.left;
        } else if (tabBounds.right > viewportBounds.right) {
          viewport.scrollLeft += tabBounds.right - viewportBounds.right;
        }
      }
      revealedTab = tab;
      hadOverflow = overflow;
    });

    // Opening /work/<sid> opens that session or live terminal as a tab (or selects it in the orchestrator).
    // Closed/exited terminals never linger as tabs: close them and navigate away instead of re-adding.
    effect(() => {
      const it = this.activeItem();
      if (!it) return;
      untracked(() => {
        if (it.sessionKind === 'terminal') {
          if (it.live) {
            this.tabStore.addTerminal(it.id);
          } else {
            if (this.confirmClose()?.id === it.id) this.confirmClose.set(null);
            if (this.tabStore.ids().includes(it.id)) {
              this.closeTab(it.id);
            } else if (!this.router.currentNavigation()) {
              this.select(ORCHESTRATOR);
            }
          }
        } else {
          this.tabStore.add(it.id);
        }
      });
    });
    // Automatically remove any terminal tab whose shell has exited (the same as clicking "X").
    effect(() => {
      const byId = this.work.byId();
      const exited = this.tabStore.tabs().filter((t) => {
        if (t.kind === 'file') return false;
        const it = byId[t.id];
        return !!it && it.sessionKind === 'terminal' && !it.live;
      });
      if (exited.length === 0) return;
      untracked(() => {
        const active = this.activeId();
        let activeExited = false;
        for (const t of exited) {
          if (t.kind === 'file') continue;
          if (this.confirmClose()?.id === t.id) this.confirmClose.set(null);
          if (t.id === active) {
            activeExited = true;
            continue;
          }
          this.tabStore.closeTab(t.id);
        }
        if (activeExited) this.closeTab(active);
      });
    });
    effect(() => {
      const c = this.orchestratorChat();
      if (c && this.orch.activeSessionId() !== c.id) {
        untracked(() => void this.orch.selectSession(c.id));
      }
    });
    effect(() => {
      if (this.ui.firstRun()) untracked(() => this.sawFirstRun.set(true));
    });
    // Focus the prompt textarea when switching tabs, provided the target tab has an
    // active prompt and its transcript is pinned to the bottom (not scrolled up/paused).
    let prevActiveTabId: string | null = null;
    effect(() => {
      const id = this.activeId();
      const switched = prevActiveTabId !== null && prevActiveTabId !== id;
      prevActiveTabId = id;
      if (!switched || !id) return;
      untracked(() => {
        if (this.keepTabFocus) {
          this.keepTabFocus = false;
          return;
        }
        if (this.renamingTabId() || this.confirmClose()) return;
        afterNextRender(
          () => {
            if (this.activeId() !== id || this.renamingTabId() || this.confirmClose()) return;
            if (document.querySelector('dialog[open]')) return;
            if (id === ORCHESTRATOR) {
              this.chatView()?.focusPromptIfPinned();
            } else {
              this.sessionTab()?.focusPromptIfPinned();
            }
          },
          { injector: this.injector },
        );
      });
    });
    // Forget tabs whose session is gone or whose terminal has exited once everything has loaded.
    effect(() => {
      if (!this.ui.workLoaded()) return;
      const byId = this.work.byId();
      if (Object.keys(byId).length === 0) return;
      // A file tab's session may be an orchestrator chat, which the work list doesn't hold.
      const chats = this.orch.sessions();
      untracked(() =>
        this.tabStore.prune((id) => {
          const it = byId[id];
          if (it) return !(it.sessionKind === 'terminal' && !it.live);
          return chats.some((c) => c.id === id);
        }),
      );
    });
    inject(HotkeyService).register((action) => {
      if (action.kind === 'select-tab') {
        const t = this.tabs()[action.index];
        if (!t) return false;
        this.select(t.id);
        return true;
      }
      if (action.kind === 'close-tab') {
        const id = this.activeId();
        if (!id || id === ORCHESTRATOR) return false;
        this.close(id);
        return true;
      }
      return false;
    });
  }

  select(id: string): void {
    if (id === ORCHESTRATOR) {
      void this.router.navigate(['/work']);
      return;
    }
    if (isLoginTabId(id)) {
      void this.router.navigate(['/work'], { queryParams: { login: loginPtyIdFromTab(id) } });
      return;
    }
    if (this.tabStore.file(id)) {
      void this.router.navigate(['/work'], { queryParams: { file: id } });
      return;
    }
    const it = this.work.byId()[id];
    if (it) {
      if (it.chat?.fleet_tools) {
        void this.orch.selectSession(it.id);
        void this.router.navigate(['/work']);
        return;
      }
      void this.router.navigate(['/work', it.sid]);
    }
  }

  openItem(it: WorkItem): void {
    this.select(it.id);
  }

  /** A running command asks before its terminal is closed (and the shell ended). */
  readonly confirmClose = signal<{ id: string; command: string } | null>(null);

  /**
   * Closes a tab. A user's terminal ends with it, as in every terminal app: at its prompt
   * at once, with a command running after a confirmation. An agent's session only loses
   * its view; it keeps running.
   */
  close(id: string): void {
    if (this.renamingTabId() === id) {
      this.cancelTabRename(false);
    }
    if (isLoginTabId(id)) {
      const ptyId = loginPtyIdFromTab(id);
      const wasActive = this.activeId() === id;
      this.relogin.cancelHandover(ptyId);
      if (wasActive) this.select(ORCHESTRATOR);
      return;
    }
    if (this.tabStore.file(id)) {
      this.closeTab(id);
      return;
    }
    const it = this.work.byId()[id];
    if (it?.sessionKind === 'terminal' && it.live) {
      const a = this.work.taskActivity(id);
      if (a?.state === 'working') {
        this.confirmClose.set({ id, command: a.label || 'A command' });
        return;
      }
      void this.endTerminal(id);
    }
    this.closeTab(id);
  }

  terminate(id: string): void {
    this.confirmClose.set(null);
    void this.endTerminal(id);
    this.closeTab(id);
  }

  private async endTerminal(id: string): Promise<void> {
    try {
      await this.api.closeTerminal(id);
    } catch {
      // The tab closes either way; the session list still shows a terminal that didn't end.
    }
  }

  private closeTab(id: string): void {
    const wasActive = this.activeId() === id;
    const next = this.tabStore.closeTab(id);
    if (wasActive) this.select(next ? (next.kind === 'file' ? next.key : next.id) : ORCHESTRATOR);
  }

  /** Arrow keys move along the tabs, Home/End jump, Delete closes (not the orchestrator). */
  onTabKey(ev: KeyboardEvent): void {
    if ((ev.target as HTMLElement).getAttribute('role') !== 'tab') return;
    const list = this.tabs();
    const i = list.findIndex((t) => t.id === this.activeId());
    let next = -1;
    if (ev.key === 'ArrowRight') next = (i + 1) % list.length;
    else if (ev.key === 'ArrowLeft') next = (i - 1 + list.length) % list.length;
    else if (ev.key === 'Home') next = 0;
    else if (ev.key === 'End') next = list.length - 1;
    else if ((ev.key === 'Delete' || ev.key === 'Backspace') && list[i] && list[i].id !== ORCHESTRATOR) {
      ev.preventDefault();
      this.close(list[i].id);
      return;
    }
    if (next < 0) return;
    ev.preventDefault();
    this.keepTabFocus = true;
    this.select(list[next].id);
    afterNextRender(() => document.getElementById(`sy-ctab-${list[next].id}`)?.focus(), { injector: this.injector });
  }

  /** Begins an in-place rename right on the tab strip for a chat tab. */
  startTabRename(id: string): void {
    const tab = this.tabs().find((t) => t.id === id);
    if (!tab?.canRename) return;
    const current = this.work.byId()[id]?.chat?.title || tab.fullTitle || tab.label;
    this.renameHandled = false;
    this.renameDraft.set(current);
    this.renamingTabId.set(id);
    const focusInput = () => {
      const el = document.getElementById(`sy-ctab-rename-${id}`) as HTMLInputElement | null;
      if (!el) return;
      el.focus();
      el.select();
    };
    afterNextRender(() => queueMicrotask(focusInput), { injector: this.injector });
  }

  onTabRenameKey(ev: KeyboardEvent): void {
    ev.stopPropagation();
    if (ev.key === 'Enter' && !ev.isComposing) {
      ev.preventDefault();
      void this.commitTabRename();
    } else if (ev.key === 'Escape') {
      ev.preventDefault();
      this.cancelTabRename(true);
    }
  }

  async commitTabRename(): Promise<void> {
    if (this.renameHandled) return;
    const id = this.renamingTabId();
    if (!id) return;
    const next = this.renameDraft().trim();
    const current = (this.work.byId()[id]?.chat?.title ?? '').trim();
    this.renameHandled = true;
    this.renamingTabId.set(null);
    if (!next || next === current) return;
    try {
      await this.orch.renameSession(id, next);
    } catch {
      // Leave the existing title in place on failure.
    }
  }

  cancelTabRename(restoreFocus = false): void {
    const id = this.renamingTabId();
    this.renameHandled = true;
    this.renamingTabId.set(null);
    if (restoreFocus && id) {
      afterNextRender(() => document.getElementById(`sy-ctab-${id}`)?.focus(), { injector: this.injector });
    }
  }

  /** From the welcome: switch to the orchestrator chat with the first message ready. */
  startChatting(text: string): void {
    this.welcomeDismissed.set(true);
    afterNextRender(
      () => {
        const composer = this.chatView()?.composer();
        composer?.setDraft(text);
        composer?.focus();
      },
      { injector: this.injector },
    );
  }

}
