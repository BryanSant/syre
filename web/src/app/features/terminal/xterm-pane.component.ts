import {
  Component,
  ElementRef,
  OnDestroy,
  afterNextRender,
  computed,
  effect,
  inject,
  input,
  signal,
  untracked,
  viewChild,
} from '@angular/core';
import { FitAddon } from '@xterm/addon-fit';
import { WebLinksAddon } from '@xterm/addon-web-links';
import { WebglAddon } from '@xterm/addon-webgl';
import { Terminal } from '@xterm/xterm';
import { FRAME_PTY_DATA, FRAME_PTY_SNAPSHOT } from '../../core/models/syre.models';
import {
  EMPTY_PAGER_VIEW,
  UNPAGED_SCROLLBACK,
  PagerView,
  TerminalPager,
  posFromThumb,
  thumbGeometry,
} from './terminal-pager';
import { ApiClientService } from '../../core/services/api-client.service';
import { SyreSocketService } from '../../core/services/syre-socket.service';
import { ThemeService } from '../../core/services/theme.service';
import { FleetStore } from '../../core/state/fleet.store';
import { TakenControlStore } from '../../core/state/taken-control.store';
import { IconComponent } from '../../shared/icon.component';
import { ToastService } from '../../shared/toast/toast.service';
import { TooltipDirective } from '../../shared/tooltip.directive';
import { ContextMenuDirective } from '../../shared/context-menu/context-menu.directive';
import { isApplePlatform, resolveHotkey } from '../../layout/hotkey.service';
import { ContextMenuEntry, ContextMenuProvider } from '../../shared/context-menu/context-menu.models';
import { ContextMenuService } from '../../shared/context-menu/context-menu.service';
import { causeLine } from '../../core/models/control.models';
import { ControlStore } from '../../core/state/control.store';
import { SessionControlsComponent } from '../control/session-controls.component';

@Component({
  selector: 'app-xterm-pane',
  standalone: true,
  imports: [TooltipDirective, IconComponent, SessionControlsComponent, ContextMenuDirective],
  styles: [
    `
      /* Our scrollbar spans the whole history; xterm's covers only its window. */
      .sy-paged ::ng-deep .xterm .xterm-scrollable-element > .scrollbar.vertical {
        display: none !important;
      }
      .sy-thumb {
        background: rgba(255, 255, 255, 0.14);
      }
      .sy-rail:hover .sy-thumb,
      .sy-thumb:active {
        background: rgba(255, 255, 255, 0.26);
      }
      .sy-hrow {
        white-space: pre;
        overflow: hidden;
      }
      .sy-hrow-loading {
        background: linear-gradient(90deg, transparent, rgba(255, 255, 255, 0.04) 30%, transparent 70%);
      }
      .sy-hrow-hit {
        background: rgba(217, 160, 67, 0.22);
      }
      .sy-term-tools {
        opacity: 0;
        transition: opacity 120ms;
      }
      .sy-term-viewport:hover .sy-term-tools,
      .sy-term-tools:focus-within,
      .sy-term-tools-on {
        opacity: 1;
      }
      .sy-tool {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        width: 22px;
        height: 22px;
        border-radius: 5px;
        border: 1px solid #2a2c33;
        background: #18191c;
        color: #8e9098;
        cursor: pointer;
      }
      .sy-tool:hover {
        color: #ececed;
      }
      /* Force dark tokens inside the terminal pane (e.g. Windows workers in light mode). */
      .sy-term-dark {
        --sy-bg-canvas: #111214;
        --sy-bg-chrome: #16171a;
        --sy-bg-elevated: #222328;
        --sy-text: #ececed;
        --sy-text-secondary: #9a9ca4;
        --sy-text-muted: #8f9199;
        --sy-scrollbar-thumb: rgba(255, 255, 255, 0.1);
        --sy-scrollbar-thumb-hover: rgba(255, 255, 255, 0.18);
        color-scheme: dark;
      }
    `,
  ],
  template: `
    <div
      class="h-full w-full flex flex-col"
      [class.p-2]="framed()"
      [class.bg-[#111214]]="true"
      [class.sy-term-dark]="darkTheme()"
      [attr.data-term-theme]="darkTheme() ? 'dark' : 'light'"
    >
      <!-- Herdr-style Framed Terminal Container -->
      <div
        class="flex flex-col flex-1 min-h-0 w-full bg-[var(--sy-bg-canvas)] overflow-hidden transition-colors"
        [class.rounded-lg]="framed()"
        [class.border]="framed()"
        [class.border-[#4a668a]]="framed() && interactiveMode() && task()?.status !== 'waiting_input'"
        [class.border-[#d9a043]/70]="framed() && task()?.status === 'waiting_input'"
        [class.border-[#26282e]]="framed() && !interactiveMode() && task()?.status !== 'waiting_input'"
      >
        <!-- Whisper-slim Frame Header (32px, Herdr style) -->
        @if (!embedded() && !bare()) {
          <div class="h-8 flex items-center justify-between gap-2 px-3 border-b border-[#22242a] bg-[#151619] shrink-0">
            <div class="flex items-center gap-2 min-w-0 fs-12">
              <app-icon [name]="task()?.agent || 'shell'" [size]="13" />
              <span class="font-medium text-[var(--sy-text)] shrink-0">{{ displayAgent() }}</span>
              <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] truncate">
                {{ task()?.effective_dir || task()?.workdir }}
              </span>
              @if (task()?.branch) {
                <span class="hidden sm:inline-flex items-center gap-1 fs-11 font-mono-ide text-[var(--sy-text-muted)] shrink-0">
                  <app-icon name="git-branch" [size]="11" />
                  {{ task()?.branch }}
                </span>
              }
              @if (task()?.model) {
                <span class="hidden md:inline-block rounded px-1.5 py-0.5 fs-10 font-mono-ide bg-[var(--sy-raised)] text-[var(--sy-text-secondary)] shrink-0">
                  {{ task()?.model }}
                </span>
              }
            </div>

            <div class="flex items-center gap-1.5 shrink-0">
              <!-- Live Status Pill -->
              @if (task()?.status === 'waiting_input') {
                <span class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 fs-10 font-medium bg-[#d9a043]/15 text-[var(--sy-amber)]">
                  <span class="h-1.5 w-1.5 rounded-full bg-[#d9a043] animate-pulse"></span>
                  Decision
                </span>
              } @else if (task()?.status === 'suspended') {
                <span
                  class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 fs-10 font-medium bg-[var(--sy-violet-soft)] text-[var(--sy-violet)]"
                  data-status="suspended"
                  [syTooltip]="causeText() || 'Processes frozen; resume to continue'"
                >
                  <app-icon name="pause" [size]="9" />
                  {{ task()?.suspended_by === 'pause' ? 'Paused' : 'Suspended' }}
                </span>
              } @else if (task()?.status === 'completed' || task()?.status === 'failed' || task()?.status === 'canceled') {
                <span
                  class="rounded px-1.5 py-0.5 fs-10 font-mono-ide"
                  [class.text-[#69b879]]="task()?.status === 'completed'"
                  [class.text-[#e05d5d]]="task()?.status === 'failed'"
                  [class.text-[#8e9098]]="task()?.status === 'canceled'"
                  [syTooltip]="causeText()"
                >
                  {{ task()?.status }}
                </span>
              }
              @if (hold(); as h) {
                <span
                  class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 fs-10 font-medium bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]"
                  data-testid="session-hold"
                  [syTooltip]="h.summary + ' — automatic actions are blocked until it is released'"
                >
                  <app-icon name="lock" [size]="9" />
                  Held
                </span>
              }

              <!-- Read-Only vs Interactive Segmented Toggle -->
              <button
                type="button"
                (click)="toggleInteractive()"
                class="sy-hit inline-flex items-center gap-1.5 rounded-md px-2 py-0.5 fs-11 font-medium border transition cursor-pointer"
                [class.border-[#4a668a]]="interactiveMode()"
                [class.bg-[#4a668a]/20]="interactiveMode()"
                [class.text-[#d8e6f7]]="interactiveMode()"
                [class.border-[#2a2c33]]="!interactiveMode()"
                [class.bg-[#1d1e22]]="!interactiveMode()"
                [class.text-[#8e9098]]="!interactiveMode()"
                [class.hover:text-[#ececed]]="!interactiveMode()"
              >
                <app-icon [name]="interactiveMode() ? 'unlock' : 'lock'" [size]="11" />
                <span>{{ interactiveMode() ? 'Interactive' : 'Read-Only' }}</span>
              </button>

              @if (task(); as t) {
                @if (t.origin !== 'external') {
                  <sy-session-controls kind="task" [sessionId]="t.id" [status]="t.status" [compact]="true" />
                }
              }
            </div>
          </div>
        }

        <!-- Subtle Read-Only Toast Hint -->
        @if (readOnlyToast()) {
          <div class="px-3 py-1.5 bg-[#1e1d18] border-b border-[#d9a043]/30 fs-11 text-[var(--sy-amber)] flex items-center justify-between shrink-0">
            <span>Read-Only observation mode — click <strong>Read-Only</strong> to take interactive control.</span>
            <button type="button" (click)="toggleInteractive()" class="sy-hit underline font-medium ml-2 cursor-pointer">
              Take Control
            </button>
          </div>
        }

        <!-- Terminal Viewport: live xterm, the paged-in history laid over it, one scrollbar (SYR-HXACJ) -->
        <div
          class="sy-term-viewport flex-1 min-h-0 w-full relative bg-[var(--sy-bg-canvas)]"
          data-testid="terminal-viewport"
          [syContextMenu]="terminalContextMenu"
          [attr.data-mode]="pv().mode"
          [attr.data-buffer-lines]="pv().bufferLines"
          [attr.data-history-lines]="pv().history"
          [attr.data-total-lines]="pv().total"
          [attr.data-cached-lines]="pv().cachedLines"
          [attr.data-pos]="pv().pos"
        >
          <div #termHost class="absolute inset-0 overflow-hidden bg-[var(--sy-bg-canvas)]" [class.sy-paged]="pagedRail()"></div>

          @if (pv().mode === 'history') {
            <div
              #historyEl
              class="sy-history absolute inset-y-0 left-0 right-2.5 overflow-hidden bg-[var(--sy-bg-canvas)] text-[var(--sy-text)] outline-none select-text"
              tabindex="0"
              data-testid="terminal-history"
              [style.font-family]="fontFamily"
              [style.font-size.px]="fontPx()"
              [style.font-weight]="fontWeight"
              [style.padding-top.px]="screenInset().top"
              [style.padding-left.px]="screenInset().left"
              (wheel)="onHistoryWheel($event)"
              (keydown)="onHistoryKey($event)"
            >
              @for (row of pv().view; track $index) {
                <div
                  class="sy-hrow"
                  [style.height.px]="rowPx()"
                  [style.line-height.px]="rowPx()"
                  [class.sy-hrow-loading]="row.loading"
                  [class.sy-hrow-hit]="row.line >= 0 && row.line === pv().highlight"
                  [attr.data-line]="row.line"
                  >@for (seg of row.segments; track $index) {<span [style]="seg.style">{{ seg.text }}</span>}</div
                >
              }
            </div>
          }

          @if (pagedRail()) {
            <div
              class="sy-rail absolute top-0 bottom-0 right-0 w-2.5 z-10"
              data-testid="terminal-scrollbar"
              (pointerdown)="onRailDown($event)"
            >
              <div
                class="sy-thumb absolute left-0.5 right-0.5 rounded-full"
                data-testid="terminal-scroll-thumb"
                [style.top.px]="thumb().top"
                [style.height.px]="thumb().height"
                (pointerdown)="onThumbDown($event)"
              ></div>
            </div>
          }

          <div
            class="sy-term-tools absolute top-1.5 right-4 z-20 flex items-center gap-1"
            [class.sy-term-tools-on]="pv().mode === 'history' || findOpen()"
          >
            @if (findOpen()) {
              <div class="flex items-center gap-1 rounded-md border border-[#2a2c33] bg-[#18191c] px-1.5 py-0.5">
                <input
                  #findInput
                  class="w-40 bg-transparent fs-11 font-mono-ide text-[var(--sy-text)] outline-none placeholder:text-[#6b6d75]"
                  placeholder="Find in scrollback"
                  data-testid="term-find-input"
                  [value]="findQuery()"
                  (input)="findQuery.set($any($event.target).value)"
                  (keydown)="onFindKey($event)"
                />
                <span class="fs-10 font-mono-ide text-[var(--sy-text-muted)] min-w-8 text-right" data-testid="term-find-count">{{ findLabel() }}</span>
                <button type="button" class="sy-hit px-0.5 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)]" (click)="closeFind()" aria-label="Close find">
                  <app-icon name="x" [size]="11" />
                </button>
              </div>
            }
            <button type="button" class="sy-tool" data-testid="term-jump-start" aria-label="Jump to start" syTooltip="Jump to the first line" (click)="jumpToStart()">
              <app-icon name="arrow-up-to-line" [size]="11" />
            </button>
            <button type="button" class="sy-tool" data-testid="term-find-open" aria-label="Find in scrollback" [syTooltip]="'Find in the whole scrollback (' + findShortcut + ')'" (click)="openFind()">
              <app-icon name="search" [size]="11" />
            </button>
            <button type="button" class="sy-tool" data-testid="term-save" [attr.aria-label]="saved() ? 'Session saved' : 'Save scrollback'" [syTooltip]="saving() ? 'Saving…' : saved() ? 'Saved' : 'Save scrollback to ~/.syre/sessions'" [disabled]="saving()" (click)="saveSession()">
              <app-icon [name]="saved() ? 'check' : 'save'" [size]="11" />
            </button>
            @if (pv().mode === 'history') {
              <button type="button" class="sy-tool" data-testid="term-to-live" aria-label="Back to live output" syTooltip="Back to live output" (click)="toLive()">
                <app-icon name="arrow-down" [size]="11" />
              </button>
            }
          </div>
        </div>

        <!-- Mobile Touch Quick-Keys (only when Interactive on < 768px) -->
        @if (interactiveMode()) {
          <div class="md:hidden flex items-center justify-around gap-1.5 px-2 py-1.5 border-t border-[#22242a] bg-[var(--sy-bg-chrome)] shrink-0">
            <button type="button" (click)="sendKey('\x03')" class="sy-hit flex-1 rounded bg-[var(--sy-bg-elevated)] active:bg-[#d9a043]/25 border border-[#2e3038] py-1.5 fs-11 font-mono-ide text-[var(--sy-amber)]">
              Ctrl+C
            </button>
            <button type="button" (click)="sendKey('\x1b')" class="sy-hit flex-1 rounded bg-[var(--sy-bg-elevated)] active:bg-white/10 border border-[#2e3038] py-1.5 fs-11 font-mono-ide text-[var(--sy-text)]">
              Esc
            </button>
            <button type="button" (click)="sendKey('\t')" class="sy-hit flex-1 rounded bg-[var(--sy-bg-elevated)] active:bg-white/10 border border-[#2e3038] py-1.5 fs-11 font-mono-ide text-[var(--sy-text)]">
              Tab
            </button>
            <button type="button" (click)="sendKey('\r')" class="sy-hit flex-1 rounded bg-[#4a668a]/30 active:bg-[#4a668a]/50 border border-[#4a668a]/60 py-1.5 fs-11 font-mono-ide text-[var(--sy-text)]">
              Enter
            </button>
          </div>
        }
      </div>
    </div>
  `,
})
export class XtermPaneComponent implements OnDestroy {
  readonly findShortcut = isApplePlatform() ? '⌘F' : 'Ctrl+Shift+F';
  readonly taskId = input.required<string>();
  /** Optional worker ID for non-task PTYs (e.g. login handover). */
  readonly workerId = input<string | undefined>(undefined);
  readonly visible = input<boolean>(true);
  readonly embedded = input<boolean>(false);
  /** No frame header (the host shows its own, e.g. a Wall tile); Take Control still applies. */
  readonly bare = input<boolean>(false);
  /** The rounded frame and padding (classic tabs); hosts with their own frame drop it. */
  readonly framed = computed(() => !this.embedded() && !this.bare());

  private readonly socket = inject(SyreSocketService);
  private readonly api = inject(ApiClientService);
  private readonly fleetStore = inject(FleetStore);
  private readonly tabsStore = inject(TakenControlStore);
  private readonly contextMenu = inject(ContextMenuService);

  readonly terminalContextMenu: ContextMenuProvider = () => {
    const selection = this.term?.getSelection() || window.getSelection?.()?.toString() || '';
    const interactive = this.interactiveMode();
    const inHistory = this.pv().mode === 'history';
    const items: ContextMenuEntry[] = [
      {
        id: 'term-copy',
        label: 'Copy',
        icon: 'copy',
        disabled: !selection,
        action: () => this.contextMenu.copyText(selection),
      },
      {
        id: 'term-paste',
        label: 'Paste',
        disabled: !interactive,
        action: () => {
          const ta = this.term?.textarea ?? null;
          this.term?.focus();
          this.contextMenu.pasteInto(ta, (text) => this.sendKey(text));
        },
      },
      {
        id: 'term-select-all',
        label: 'Select All',
        disabled: !this.term,
        action: () => this.term?.selectAll(),
      },
      { type: 'separator' },
      {
        id: 'term-find',
        label: 'Find in Scrollback',
        icon: 'search',
        action: () => this.openFind(),
      },
      {
        id: 'term-clear',
        label: 'Clear Terminal',
        disabled: !this.term || inHistory,
        action: () => this.term?.clear(),
      },
      {
        id: 'term-save',
        label: 'Save Scrollback',
        icon: 'save',
        disabled: this.saving(),
        action: () => this.saveSession(),
      },
    ];
    return items;
  };

  private readonly termHost = viewChild<ElementRef<HTMLDivElement>>('termHost');
  private readonly historyEl = viewChild<ElementRef<HTMLDivElement>>('historyEl');
  private readonly findInput = viewChild<ElementRef<HTMLInputElement>>('findInput');

  /** Pages history in and out of memory around the live terminal (SYR-HXACJ). */
  private pager: TerminalPager | null = null;
  private readonly pagerRef = signal<TerminalPager | null>(null);
  readonly pv = computed<PagerView>(() => this.pagerRef()?.state() ?? EMPTY_PAGER_VIEW);
  /** Our scrollbar replaces xterm's while history can be paged (not in a full-screen app). */
  readonly pagedRail = computed(() => this.pv().enabled && !this.pv().alt);
  private readonly trackPx = signal(0);
  readonly rowPx = signal(16);
  /** Where xterm draws its first cell inside the viewport, so history rows line up with it. */
  readonly screenInset = signal({ top: 0, left: 0 });
  readonly thumb = computed(() => {
    const v = this.pv();
    return thumbGeometry(v.total, v.rows, v.pos, this.trackPx());
  });
  readonly fontFamily = TERMINAL_FONT_FAMILY;
  readonly fontWeight = TERMINAL_FONT_WEIGHT;
  readonly fontPx = computed(() => clampFontSize(this.fleetStore.settings().terminal_font_size));
  readonly findOpen = signal(false);
  readonly findQuery = signal('');
  private searched = '';
  private matchIndex = -1;
  private readonly toast = inject(ToastService);

  readonly findLabel = signal('');
  readonly saved = signal(false);
  readonly saving = signal(false);
  private drag: { startY: number; startTop: number } | null = null;

  readonly readOnlyToast = signal(false);
  private toastTimer: ReturnType<typeof setTimeout> | null = null;

  readonly task = computed(() => this.fleetStore.tasksById()[this.taskId()]);
  readonly worker = computed(() => {
    const wid = this.workerId() || this.task()?.worker_id;
    return wid ? this.fleetStore.workersById()[wid] : undefined;
  });
  /** PowerShell and other Windows shells assume a dark terminal background. */
  readonly darkTheme = computed(
    () => this.theme.isDark() || this.worker()?.os?.toLowerCase() === 'windows',
  );
  readonly displayAgent = computed(() => {
    switch (this.task()?.agent) {
      case 'claude':
        return 'Claude Code';
      case 'agy':
        return 'Antigravity';
      case 'grok':
        return 'Grok Build';
      case 'copilot':
        return 'GitHub Copilot';
      case 'muse':
        return 'Muse Code';
      case 'shell':
        return 'Shell';
      case 'mock':
        return 'Mock Agent';
      default:
        return this.task()?.agent || 'Terminal';
    }
  });
  readonly interactiveMode = computed(() => {
    if (this.embedded()) return true;
    return this.tabsStore.isInteractive(this.taskId());
  });
  private readonly control = inject(ControlStore);
  /** The session hold on this task (e.g. placed by Take Control). */
  readonly hold = computed(() => this.control.sessionHold(this.taskId()));
  readonly causeText = computed(() => {
    const t = this.task();
    return t?.cause ? causeLine(t.status, t.cause) : '';
  });

  private term: Terminal | null = null;
  private webgl: WebglAddon | null = null;
  private readonly theme = inject(ThemeService);
  /** Set once xterm is created so effects can react to it (afterNextRender runs after them). */
  private readonly termReady = signal<Terminal | null>(null);
  private fitAddon: FitAddon | null = null;
  private resizeObserver: ResizeObserver | null = null;
  private resizeDebounce: ReturnType<typeof setTimeout> | null = null;
  private unsubPty: (() => void) | null = null;

  private static readonly DARK_THEME = {
    background: '#111214',
    foreground: '#e4e4e7',
    cursor: '#d4d4d8',
    selectionBackground: '#4a668a55',
    black: '#18191c',
    red: '#e05d5d',
    green: '#69b879',
    yellow: '#d9a043',
    blue: '#60a5fa',
    magenta: '#b894f6',
    cyan: '#56c2c6',
    white: '#d4d4d8',
  };

  private static readonly LIGHT_THEME = {
    background: '#f5f6f8',
    foreground: '#16171a',
    cursor: '#16171a',
    selectionBackground: '#1a66c233',
    black: '#16171a',
    red: '#c43232',
    green: '#227a3c',
    yellow: '#a36508',
    blue: '#1a66c2',
    magenta: '#614bc7',
    cyan: '#0e7490',
    white: '#e4e6eb',
  };

  constructor() {
    afterNextRender(() => {
      this.initTerminal();
    });

    effect(() => {
      const term = this.termReady();
      const dark = this.darkTheme();
      if (term) {
        term.options.theme = dark ? XtermPaneComponent.DARK_THEME : XtermPaneComponent.LIGHT_THEME;
      }
    });

    effect(() => {
      const term = this.termReady();
      const visible = this.visible();
      if (!term) return;
      // Browsers cap live WebGL contexts (~16), so only visible panes hold one;
      // hidden panes fall back to xterm's DOM renderer.
      untracked(() => (visible ? this.enableWebgl(term) : this.disableWebgl()));
      if (visible) {
        setTimeout(() => this.fitAndNotify(), 25);
      }
    });

    effect(() => {
      const term = this.termReady();
      const fs = clampFontSize(this.fleetStore.settings().terminal_font_size);
      if (term && term.options.fontSize !== fs) {
        term.options.fontSize = fs;
        untracked(() => this.fitAndNotify());
      }
    });

    // (Re)bind the PTY stream whenever the taskId input changes.
    effect(() => {
      const term = this.termReady();
      const id = this.taskId();
      if (term) {
        untracked(() => this.attachPty(term, id));
      }
    });
  }

  private enableWebgl(term: Terminal): void {
    if (this.webgl) return;
    try {
      const webgl = new WebglAddon();
      webgl.onContextLoss(() => this.disableWebgl());
      term.loadAddon(webgl);
      this.webgl = webgl;
    } catch {
      // No WebGL: keep the DOM renderer.
    }
  }

  private disableWebgl(): void {
    const webgl = this.webgl;
    this.webgl = null;
    try {
      webgl?.dispose();
    } catch {
      // already disposed
    }
  }

  private attachPty(term: Terminal, taskId: string): void {
    this.unsubPty?.();
    this.unsubPty = null;
    term.reset();
    this.pager?.onSnapshot();
    if (!taskId) return;
    this.unsubPty = this.socket.subscribePty(taskId, (ev) => {
      const pager = this.pager;
      if (ev.frameType === FRAME_PTY_SNAPSHOT) {
        term.reset();
        pager?.onSnapshot(ev.startLine, ev.firstLine);
        if (ev.data.byteLength > 0) {
          term.write(ev.data, pager?.written(ev.data));
        }
      } else if (ev.frameType === FRAME_PTY_DATA) {
        term.write(ev.data, pager?.written(ev.data));
      }
    });
    this.fitAndNotify();
  }

  private initTerminal(): void {
    const hostEl = this.termHost()?.nativeElement;
    if (!hostEl) return;

    const term = new Terminal({
      cursorBlink: true,
      fontSize: clampFontSize(this.fleetStore.settings().terminal_font_size),
      lineHeight: 1.25,
      // xterm rasterizes glyphs onto a canvas, which skips the browser's
      // -webkit-font-smoothing and renders noticeably heavier than DOM text,
      // especially on HiDPI screens. Light/SemiBold matches the visual weight
      // of Regular/Bold elsewhere in the UI.
      fontWeight: TERMINAL_FONT_WEIGHT,
      fontWeightBold: TERMINAL_FONT_WEIGHT_BOLD,
      fontFamily: TERMINAL_FONT_FAMILY,
      theme: this.darkTheme() ? XtermPaneComponent.DARK_THEME : XtermPaneComponent.LIGHT_THEME,
      // The pager lowers this to TERMINAL_SCROLLBACK_BUDGET when the snapshot has line numbers.
      scrollback: UNPAGED_SCROLLBACK,
    });

    const fitAddon = new FitAddon();
    term.loadAddon(fitAddon);
    term.loadAddon(new WebLinksAddon());
    term.open(hostEl);

    this.term = term;
    this.fitAddon = fitAddon;
    fitAddon.fit();

    const pager = new TerminalPager(term, (q) => this.api.terminalScrollback(this.taskId(), q));
    this.pager = pager;
    this.pagerRef.set(pager);
    term.attachCustomWheelEventHandler((ev) => pager.onXtermWheel(ev));
    term.attachCustomKeyEventHandler((ev) => {
      if (ev.type === 'keydown' && isFindKey(ev)) {
        ev.preventDefault();
        this.openFind();
        return false;
      }
      if (ev.type === 'keydown') {
        const hk = resolveHotkey(ev);
        if (hk && hk.kind !== 'escape') return false;
      }
      return true;
    });
    term.onScroll(() => {
      pager.prefetchNearTop();
      pager.queueRefresh();
    });
    term.onResize(() => pager.queueRefresh());
    term.buffer.onBufferChange(() => pager.queueRefresh());

    // Glyphs rasterized before the Light web font arrives are cached in the
    // texture atlas at the fallback weight; redraw once it has loaded.
    document.fonts
      ?.load(`${TERMINAL_FONT_WEIGHT} ${term.options.fontSize}px "JetBrains Mono"`)
      .then(() => {
        if (this.term === term) {
          term.clearTextureAtlas();
          term.refresh(0, term.rows - 1);
        }
      })
      .catch(() => undefined);

    term.onData((data) => {
      if (!this.interactiveMode()) {
        this.showReadOnlyToast();
        return;
      }
      this.socket.sendPtyStdin(this.taskId(), data);
    });

    this.resizeObserver = new ResizeObserver(() => {
      if (this.resizeDebounce) clearTimeout(this.resizeDebounce);
      this.resizeDebounce = setTimeout(() => this.fitAndNotify(), 100);
    });
    this.resizeObserver.observe(hostEl);
    // Publishing the terminal triggers the font-size and PTY-binding effects.
    this.termReady.set(term);
  }

  private fitAndNotify(): void {
    if (!this.fitAddon || !this.term) return;
    try {
      this.fitAddon.fit();
      const cols = this.term.cols;
      const rows = this.term.rows;
      this.trackPx.set(this.termHost()?.nativeElement.clientHeight ?? 0);
      const host = this.termHost()?.nativeElement.getBoundingClientRect();
      const screen = this.term.element?.querySelector('.xterm-screen')?.getBoundingClientRect();
      if (host && screen) this.screenInset.set({ top: screen.top - host.top, left: screen.left - host.left });
      if (this.pager) {
        this.rowPx.set(this.pager.rowHeight());
        this.pager.refresh();
      }
      if (cols > 0 && rows > 0) {
        this.socket.sendPtyResize(this.taskId(), cols, rows);
      }
    } catch {
      // Ignore while hidden
    }
  }

  private showReadOnlyToast(): void {
    this.readOnlyToast.set(true);
    if (this.toastTimer) clearTimeout(this.toastTimer);
    this.toastTimer = setTimeout(() => this.readOnlyToast.set(false), 3200);
  }

  toggleInteractive(): void {
    this.tabsStore.toggleInteractiveMode(this.taskId());
    this.readOnlyToast.set(false);
    // Audit signal only (fire-and-forget): the toggle itself stays client-side.
    this.api.setTaskControl(this.taskId(), this.interactiveMode()).catch(() => undefined);
    if (this.interactiveMode()) {
      this.term?.focus();
    }
  }

  sendKey(seq: string): void {
    if (!this.interactiveMode()) return;
    this.socket.sendPtyStdin(this.taskId(), seq);
  }

  /** The history view's wheel: scrolls history, and back into xterm past its end. */
  onHistoryWheel(ev: WheelEvent): void {
    ev.preventDefault();
    this.pager?.wheel(ev);
  }

  onHistoryKey(ev: KeyboardEvent): void {
    const pager = this.pager;
    if (!pager) return;
    const rows = this.pv().rows;
    const nav: Record<string, () => void> = {
      PageUp: () => pager.scrollBy(-rows),
      PageDown: () => pager.scrollBy(rows),
      ArrowUp: () => pager.scrollBy(-1),
      ArrowDown: () => pager.scrollBy(1),
      Home: () => pager.jumpToStart(),
      End: () => this.toLive(),
      Escape: () => this.toLive(),
    };
    if (nav[ev.key]) {
      ev.preventDefault();
      nav[ev.key]();
      return;
    }
    if (isFindKey(ev)) {
      ev.preventDefault();
      this.openFind();
      return;
    }
    // Copying a selection stays in the history view; typing goes back to the terminal.
    if (ev.metaKey || ev.ctrlKey || ev.altKey || ev.key.length !== 1) return;
    this.toLive();
  }

  /** The track: a click pages toward it; the thumb itself drags. */
  onRailDown(ev: PointerEvent): void {
    if (ev.target !== ev.currentTarget) return;
    ev.preventDefault();
    const rect = (ev.currentTarget as HTMLElement).getBoundingClientRect();
    const t = this.thumb();
    const y = ev.clientY - rect.top;
    const rows = this.pv().rows;
    if (y < t.top) this.pager?.scrollBy(-rows);
    else if (y > t.top + t.height) this.pager?.scrollBy(rows);
  }

  onThumbDown(ev: PointerEvent): void {
    ev.preventDefault();
    ev.stopPropagation();
    const el = ev.currentTarget as HTMLElement;
    el.setPointerCapture?.(ev.pointerId);
    this.drag = { startY: ev.clientY, startTop: this.thumb().top };
    const move = (e: PointerEvent) => {
      if (!this.drag) return;
      const v = this.pv();
      const t = this.thumb();
      const top = this.drag.startTop + (e.clientY - this.drag.startY);
      this.pager?.scrollTo(posFromThumb(top, v.total, v.rows, this.trackPx(), t.height));
    };
    const up = () => {
      this.drag = null;
      el.removeEventListener('pointermove', move);
      el.removeEventListener('pointerup', up);
      el.removeEventListener('pointercancel', up);
    };
    el.addEventListener('pointermove', move);
    el.addEventListener('pointerup', up);
    el.addEventListener('pointercancel', up);
  }

  /** The first line the worker retains, paged in. */
  jumpToStart(): void {
    this.pager?.jumpToStart();
    this.focusHistory();
  }

  toLive(): void {
    this.pager?.toLive();
    this.term?.focus();
  }

  private focusHistory(): void {
    setTimeout(() => this.historyEl()?.nativeElement.focus({ preventScroll: true }));
  }

  openFind(): void {
    this.findOpen.set(true);
    setTimeout(() => {
      const el = this.findInput()?.nativeElement;
      el?.focus();
      el?.select();
    });
  }

  closeFind(): void {
    this.findOpen.set(false);
    this.findLabel.set('');
    this.searched = '';
    this.matchIndex = -1;
    if (this.pv().mode !== 'history') this.term?.focus();
  }

  /** Enter finds the next older match (newest first), Shift+Enter the next newer. */
  async onFindKey(ev: KeyboardEvent): Promise<void> {
    if (ev.key === 'Escape') {
      ev.preventDefault();
      this.closeFind();
      return;
    }
    if (ev.key !== 'Enter') return;
    ev.preventDefault();
    const pager = this.pager;
    const q = this.findQuery().trim();
    if (!pager || !q) return;
    if (q !== this.searched) {
      this.searched = q;
      this.findLabel.set('…');
      const n = await pager.search(q);
      this.matchIndex = n;
      if (n === 0) {
        this.findLabel.set('0/0');
        return;
      }
    }
    const n = pager.matchCount;
    if (n === 0) return;
    this.matchIndex = ev.shiftKey ? Math.min(n - 1, this.matchIndex + 1) : Math.max(0, this.matchIndex - 1);
    this.findLabel.set(`${n - this.matchIndex}/${n}`);
    await pager.showMatch(this.matchIndex);
  }

  /** Saves the whole retained scrollback (ANSI stripped) to ~/.syre/sessions on the hub. */
  async saveSession(): Promise<void> {
    if (this.saving()) return;
    this.saving.set(true);
    try {
      const res = await this.api.saveTask(this.taskId());
      this.saved.set(true);
      setTimeout(() => this.saved.set(false), 1500);
      this.toast.showSessionSaved(res);
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Could not save session';
      this.toast.showError('Could not save session', msg);
    } finally {
      this.saving.set(false);
    }
  }

  ngOnDestroy(): void {
    if (this.toastTimer) clearTimeout(this.toastTimer);
    if (this.resizeDebounce) clearTimeout(this.resizeDebounce);
    this.resizeObserver?.disconnect();
    this.unsubPty?.();
    this.disableWebgl();
    this.term?.dispose();
  }
}

export const DEFAULT_TERMINAL_FONT_SIZE = 13;

export const TERMINAL_FONT_FAMILY =
  '"JetBrainsMono Nerd Font Mono", "JetBrainsMono Nerd Font", "JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace';

/** Cmd+F, or Ctrl+Shift+F (Ctrl+F alone is the shell's forward-char). */
function isFindKey(ev: KeyboardEvent): boolean {
  const f = ev.key === 'f' || ev.key === 'F';
  return f && ((ev.metaKey && !ev.ctrlKey) || (ev.ctrlKey && ev.shiftKey));
}

/** Settings allow 10-24px; anything else (unset, corrupt) falls back to the default. */
export const TERMINAL_FONT_WEIGHT = 300;
export const TERMINAL_FONT_WEIGHT_BOLD = 600;

export function clampFontSize(size: number | undefined): number {
  return typeof size === 'number' && size >= 10 && size <= 24 ? size : DEFAULT_TERMINAL_FONT_SIZE;
}
