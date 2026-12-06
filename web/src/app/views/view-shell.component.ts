import { PeopleStore } from '../core/state/people.store';
import { DOCUMENT } from '@angular/common';
import { ChangeDetectionStrategy, Component, DestroyRef, ElementRef, afterNextRender, computed, inject, viewChild } from '@angular/core';
import { toSignal } from '@angular/core/rxjs-interop';
import { NavigationEnd, Router, RouterLink, RouterLinkActive, RouterOutlet } from '@angular/router';
import { filter, map } from 'rxjs';
import { AuthService } from '../core/services/auth.service';
import { HostService } from '../core/services/host.service';
import { SyreSocketService } from '../core/services/syre-socket.service';
import { ControlStore } from '../core/state/control.store';
import { FleetStore } from '../core/state/fleet.store';
import { phoneSignal } from './media';
import { DecisionsStore } from '../core/state/decisions.store';
import { fromTextField } from '../core/state/questions-logic';
import { WorkStore } from '../core/state/work.store';
import { PauseEverythingComponent, PausedBannerComponent, shortWhen } from '../features/control/pause-everything.component';
import { IconComponent } from '../shared/icon.component';
import { TooltipDirective } from '../shared/tooltip.directive';
import { VIEWS } from '../app.routes';
import { FleetStripComponent } from './work/fleet-strip.component';
import { UpdateBannerComponent } from '../features/update/update-banner.component';
import { ariaShortcut, isApplePlatform, shortcutLabel } from '../layout/hotkey.service';
import { VIEW_PANELS, ViewUiStore, PanelSide } from './view-ui.store';

/** Keys 1–5 switch views unless the user is typing or a dialog is open. */
export function viewForKey(ev: Pick<KeyboardEvent, 'key' | 'metaKey' | 'ctrlKey' | 'altKey' | 'shiftKey' | 'target' | 'defaultPrevented'>): string | null {
  if (ev.metaKey || ev.ctrlKey || ev.altKey || ev.shiftKey || ev.defaultPrevented) return null;
  if (fromTextField(ev.target)) return null;
  const el = ev.target as HTMLElement | null;
  if (el?.closest?.('dialog[open], [aria-modal="true"], .xterm')) return null;
  return VIEWS.find((v) => v.key === ev.key)?.id ?? null;
}

/**
 * VS Code's side bar keys: ⌘B toggles the left panel and ⌥⌘B the right one (Ctrl+B and
 * Ctrl+Alt+B off Apple systems). They work while typing, but not in a dialog, and off
 * Apple systems not in a terminal, where Ctrl+B belongs to the shell (tmux's prefix).
 */
export function panelForKey(
  ev: Pick<KeyboardEvent, 'key' | 'code' | 'metaKey' | 'ctrlKey' | 'altKey' | 'shiftKey' | 'target' | 'defaultPrevented'>,
  apple: boolean,
): PanelSide | null {
  if (ev.defaultPrevented || ev.shiftKey) return null;
  if (apple ? !ev.metaKey || ev.ctrlKey : !ev.ctrlKey || ev.metaKey) return null;
  const k = ev.key.toLowerCase();
  // Option changes the character on a Mac (⌥B is "∫"), so fall back to the physical key.
  if (k !== 'b' && !(ev.altKey && ev.code === 'KeyB' && !/^[a-z]$/.test(k))) return null;
  const el = ev.target as HTMLElement | null;
  if (el?.closest?.(apple ? 'dialog[open], [aria-modal="true"]' : 'dialog[open], [aria-modal="true"], .xterm')) return null;
  return ev.altKey ? 'right' : 'left';
}

/** The narrowest width each panel breakpoint shows at (Tailwind's md and lg). */
const PANEL_MIN_WIDTH = { md: '(min-width: 768px)', lg: '(min-width: 1024px)' } as const;

/**
 * The frame around every desktop view, laid out like VS Code: the top bar (Syre mark,
 * search, decisions count, fleet state, Pause all; the desktop app's title bar), the
 * left-most Nav Bar for views 1 Work / 2 Plan / 3 Ship / 4 Fleet / 5 Observe (keys 1–5) with
 * Settings at its foot, and the full-width status bar (connection, machines, usage). The
 * header's layout buttons, or ⌘B / ⌥⌘B, show and hide the view's side panels (VIEW_PANELS). Plan,
 * Ship, Fleet and Observe also get the one-line status banner; Work has its Decisions rail instead.
 */
@Component({
  selector: 'sy-view-shell',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [RouterOutlet, RouterLink, RouterLinkActive, IconComponent, TooltipDirective, PauseEverythingComponent, PausedBannerComponent, FleetStripComponent, UpdateBannerComponent],
  host: { class: 'flex flex-col h-full min-h-0' },
  template: `
    <header #header class="flex items-center gap-2 md:gap-4 h-12 px-3 md:px-4 shrink-0 bg-[var(--sy-bg-chrome)] border-b border-[var(--sy-hairline)]" [class.!pr-0]="host.windowControls" data-testid="view-header" [attr.data-sy-titlebar]="host.titleBar() ? '' : null" [style.padding-left.px]="titleBarInset()" [style.padding-right.px]="titleBarInsetRight()">
      <div class="flex items-center gap-1.5 shrink-0" [class.md:hidden]="host.isDesktopApp && !showTitleBarBrand()">
        <a routerLink="/work" class="sy-focusable sy-hit flex items-center gap-2 rounded-[var(--sy-radius-sm)] px-1" aria-label="Syre home">
          @if (!host.isDesktopApp || showTitleBarBrand()) {
            <img src="logo.svg" width="22" height="22" alt="" />
          }
          <!-- Below md the status bar is hidden, so the connection dot stays here. -->
          <span class="md:hidden h-2 w-2 rounded-full" [class.bg-[var(--sy-green)]]="healthy()" [class.bg-[var(--sy-text-muted)]]="!healthy()" aria-hidden="true"></span>
        </a>
        @if (showTitleBarBrand()) {
          <span class="fs-13 font-medium text-[var(--sy-text)] tracking-tight select-none" data-testid="titlebar-title">Syre</span>
        }
      </div>
      @if (phone()) {
        <a routerLink="/inbox" class="sy-btn sy-btn-sm !h-[44px]" data-testid="back-to-inbox">
          <span class="inline-flex rotate-180"><app-icon name="chevron-right" [size]="12" /></span>
          Inbox
        </a>
      }

      <div class="flex-1 hidden md:flex justify-center min-w-0">
        <button type="button" class="sy-focusable flex items-center gap-2 w-full max-w-[380px] h-8 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 fs-12.5 text-[var(--sy-text-muted)] hover:bg-[var(--sy-surface-2)]" data-testid="open-palette" aria-keyshortcuts="Meta+K Control+K" (click)="ui.paletteOpen.set(true)">
          <span class="sy-kbd">{{ paletteShortcut }}</span>
          <span class="truncate">Search work, machines, or run a command</span>
        </button>
      </div>
      <span class="flex-1 md:hidden"></span>

      @if (decisions.count() > 0) {
        <button
          type="button" (click)="decisions.open()"
          class="sy-chip sy-chip-amber min-h-8"
          [class.sy-dec-arrived]="decisions.pillAttention() === 'arrived'"
          [class.sy-dec-escalated]="decisions.pillAttention() === 'escalated'"
          [attr.data-attention]="decisions.pillAttention()"
          data-testid="decisions-count"
          [attr.aria-label]="decisions.count() + ' pending decisions'"
          syTooltip="Go through pending decisions: questions, requests, overrides, vetoes and reviews"
        >
          <app-icon name="bell" [size]="13" />
          <span class="font-mono-ide font-semibold">{{ decisions.count() }}</span>
          <span class="hidden lg:inline">decisions</span>
        </button>
      }
      <span class="hidden sm:inline font-mono-ide fs-11.5" data-testid="fleet-state" [class.text-[var(--sy-violet)]]="control.paused()" [class.text-[var(--sy-text-muted)]]="!control.paused()">{{ fleetState() }}</span>
      @if (!ui.firstRun()) {
        <sy-pause-everything />
      }
      <!-- VS Code's layout buttons: show or hide this view's side panels. Each shows at the
           widths its panel does (below them the panel is a drawer or absent). -->
      @if (layoutButtons().length) {
        <div role="group" aria-label="Layout" class="hidden md:flex items-center gap-0.5" data-testid="layout-buttons">
          @for (b of layoutButtons(); track b.side) {
            <button
              type="button"
              class="sy-icon-btn sy-layout-btn"
              [class]="b.cls"
              [attr.aria-label]="b.label + ' panel'"
              [attr.aria-pressed]="b.open"
              [attr.data-panel]="b.side"
              [attr.aria-keyshortcuts]="b.aria"
              [syTooltip]="(b.open ? 'Hide ' : 'Show ') + b.label + ' (' + b.keys + ')'"
              (click)="ui.togglePanel(view(), b.side)"
            >
              <app-icon [name]="'sidebar-' + b.side + (b.open ? '-on' : '')" [size]="16" />
            </button>
          }
        </div>
      }
      <!-- md and up: Settings is at the foot of the Nav Bar. -->
      <button type="button" class="sy-icon-btn md:hidden" aria-label="Settings" syTooltip="Settings" (click)="ui.settingsOpen.set(true)">
        <app-icon name="settings" [size]="16" />
      </button>
      @if (host.windowControls) {
        <div class="flex items-stretch h-full shrink-0 ml-1" data-testid="win-controls">
          <button type="button" class="sy-win-btn" aria-label="Minimize" (click)="host.minimizeWindow()">
            <svg width="10" height="10" viewBox="0 0 10 10" fill="none" aria-hidden="true">
              <path d="M1 5h8" stroke="currentColor" stroke-width="1" />
            </svg>
          </button>
          <button #winMaxBtn type="button" class="sy-win-btn sy-win-max" [attr.aria-label]="host.maximized() ? 'Restore' : 'Maximize'" (click)="host.maximizeWindow()">
            @if (host.maximized()) {
              <svg width="10" height="10" viewBox="0 0 10 10" fill="none" aria-hidden="true">
                <rect x="1.5" y="3" width="5.5" height="5.5" stroke="currentColor" stroke-width="1" />
                <path d="M3 3V1.5h5.5V7H7" stroke="currentColor" stroke-width="1" />
              </svg>
            } @else {
              <svg width="10" height="10" viewBox="0 0 10 10" fill="none" aria-hidden="true">
                <rect x="1.5" y="1.5" width="7" height="7" stroke="currentColor" stroke-width="1" />
              </svg>
            }
          </button>
          <button type="button" class="sy-win-btn sy-win-close" aria-label="Close" (click)="host.closeWindow()">
            <svg width="10" height="10" viewBox="0 0 10 10" fill="none" aria-hidden="true">
              <path d="M1.5 1.5l7 7M8.5 1.5l-7 7" stroke="currentColor" stroke-width="1.1" />
            </svg>
          </button>
        </div>
      }
    </header>

    <div class="flex flex-1 min-h-0 min-w-0">
      <nav
        aria-label="Views"
        class="hidden md:flex flex-col items-center w-12 shrink-0 bg-[var(--sy-bg-chrome)] border-r border-[var(--sy-hairline)] select-none"
        data-testid="nav-bar"
      >
        @for (v of views; track v.id) {
          <a
            [routerLink]="['/', v.id]"
            routerLinkActive="sy-nav-active"
            #rla="routerLinkActive"
            [attr.aria-label]="v.label"
            [attr.aria-current]="rla.isActive ? 'page' : null"
            [attr.aria-keyshortcuts]="v.key"
            [attr.data-view]="v.id"
            [syTooltip]="v.label + ' (' + v.key + ')'"
            syTooltipPlacement="right"
            class="sy-nav-item"
          >
            <app-icon [name]="v.icon" [size]="24" />
          </a>
        }
        <button
          type="button"
          class="sy-nav-item mt-auto"
          aria-label="Settings"
          syTooltip="Settings"
          syTooltipPlacement="right"
          data-testid="nav-settings"
          (click)="ui.settingsOpen.set(true)"
        >
          <app-icon name="settings" [size]="22" />
        </button>
      </nav>

      <div class="flex flex-col flex-1 min-w-0 min-h-0">
        <sy-paused-banner />
        <sy-update-banner />

        @if (showBanner()) {
          <div class="flex flex-wrap items-center gap-x-3.5 gap-y-1 px-4 py-1.5 fs-12.5 shrink-0 border-b border-[var(--sy-hairline)]" [class.bg-[var(--sy-amber-soft)]]="decisions.count() > 0" data-testid="status-banner" role="status">
            @if (decisions.count() > 0) {
              <button type="button" class="sy-hit font-semibold text-[var(--sy-text)] hover:underline cursor-pointer" (click)="decisions.open()">▲ {{ decisions.count() }} decision{{ decisions.count() === 1 ? '' : 's' }}</button>
            } @else {
              <span class="text-[var(--sy-text-secondary)]">No pending decisions</span>
            }
            <span>{{ counts().working }} working</span>
            <span class="text-[var(--sy-text-muted)]" aria-hidden="true">·</span>
            <span>{{ counts().queued }} queued</span>
            @if (counts().review) {
              <span class="text-[var(--sy-text-muted)]" aria-hidden="true">·</span>
              <span>{{ counts().review }} ready for review</span>
            }
            @if (counts().held) {
              <span class="text-[var(--sy-text-muted)]" aria-hidden="true">·</span>
              <span>{{ counts().held }} held or suspended</span>
            }
            <span class="text-[var(--sy-text-muted)]" aria-hidden="true">·</span>
            <span>fleet {{ ui.onlineCount() }}/{{ total() }} up</span>
          </div>
        }

        <div class="flex-1 min-h-0 relative">
          <router-outlet />
        </div>
      </div>
    </div>

    <sy-fleet-strip />
  `,
  styles: `
    /* Like VS Code, only the filled icon says the panel is showing: pressed keeps the
       unpressed color, with no raised background. */
    .sy-layout-btn[aria-pressed='true']:not(:hover) {
      background: transparent;
      box-shadow: none;
      color: var(--sy-text-secondary);
    }
    .sy-nav-item {
      position: relative;
      flex-shrink: 0;
      background: none;
      border: 0;
      padding: 0;
      cursor: pointer;
      display: flex;
      align-items: center;
      justify-content: center;
      width: 48px;
      height: 48px;
      color: var(--sy-text-muted);
      text-decoration: none;
      transition: color var(--sy-dur-fast) var(--sy-ease-out);
    }
    .sy-nav-item:hover {
      color: var(--sy-text);
    }
    .sy-nav-item:focus-visible {
      outline: none;
      background-color: var(--sy-focus-bg);
      outline-offset: -1px;
    }
    .sy-nav-item.sy-nav-active {
      color: var(--sy-nav-active-fg);
      background-color: var(--sy-nav-active-bg);
      box-shadow: inset 3px 0 0 var(--sy-accent-tab);
    }
    header[data-sy-titlebar] {
      -webkit-app-region: drag;
      app-region: drag;
    }
    header[data-sy-titlebar] a,
    header[data-sy-titlebar] button,
    header[data-sy-titlebar] input,
    header[data-sy-titlebar] [role='button'],
    header[data-sy-titlebar] [data-sy-no-drag] {
      -webkit-app-region: no-drag;
      app-region: no-drag;
    }
    /* Windows 11 Snap Layouts: let WebView2 forward hit-testing to Win32 HTMAXBUTTON. */
    header[data-sy-titlebar] .sy-win-max {
      -webkit-app-region: drag;
      app-region: drag;
    }
    .sy-win-btn {
      display: inline-flex;
      align-items: center;
      justify-content: center;
      width: 46px;
      height: 100%;
      border: 0;
      padding: 0;
      background: transparent;
      color: var(--sy-text-secondary);
      cursor: default;
      transition: background-color 100ms ease, color 100ms ease;
    }
    .sy-win-btn:hover {
      background-color: var(--sy-raised-strong);
      color: var(--sy-text);
    }
    .sy-win-close:hover {
      background-color: #c42b1c;
      color: #ffffff;
    }
  `,
})
export class ViewShellComponent {
  readonly ui = inject(ViewUiStore);
  readonly control = inject(ControlStore);
  readonly decisions = inject(DecisionsStore);
  private readonly work = inject(WorkStore);
  private readonly fleet = inject(FleetStore);
  private readonly auth = inject(AuthService);
  private readonly people = inject(PeopleStore);
  private readonly socket = inject(SyreSocketService);
  private readonly router = inject(Router);
  readonly host = inject(HostService);
  private readonly header = viewChild<ElementRef<HTMLElement>>('header');
  private readonly winMaxBtn = viewChild<ElementRef<HTMLElement>>('winMaxBtn');
  /** Show the Syre mark + title in the overlay titlebar on Windows and Linux (not macOS or non-CSD Linux). */
  readonly showTitleBarBrand = computed(() => {
    const p = this.host.info?.platform;
    return this.host.titleBar() !== null && (p === 'windows' || p === 'linux');
  });
  /** Room for the window's buttons when the desktop app's title bar is this header. */
  readonly titleBarInset = computed(() => {
    const t = this.host.titleBar();
    return t && !t.fullScreen && t.insetLeft > 0 ? t.insetLeft : null;
  });
  readonly titleBarInsetRight = computed(() => {
    const t = this.host.titleBar();
    return t && !t.fullScreen && t.insetRight > 0 ? t.insetRight : null;
  });
  readonly views = VIEWS;
  private readonly apple = isApplePlatform();
  readonly paletteShortcut = shortcutLabel('k', false, this.apple);

  private readonly url = toSignal(
    this.router.events.pipe(
      filter((e): e is NavigationEnd => e instanceof NavigationEnd),
      map((e) => e.urlAfterRedirects),
    ),
    { initialValue: this.router.url },
  );
  /** The current view's id, from the first URL segment. */
  readonly view = computed(() => this.url().split(/[/?#]/)[1] ?? '');
  readonly layoutButtons = computed(() => {
    const view = this.view();
    const panels = VIEW_PANELS[view] ?? {};
    return (['left', 'right'] as const).flatMap((side) => {
      const p = panels[side];
      // Tailwind reads these classes from this file, so they stay literal.
      const cls = p?.min === 'lg' ? 'hidden lg:inline-flex' : '';
      const alt = side === 'right';
      const keys = shortcutLabel('b', alt, this.apple);
      const aria = ariaShortcut('b', alt, this.apple);
      return p ? [{ side, label: p.label, cls, keys, aria, open: this.ui.panelOpen(view, side) }] : [];
    });
  });
  readonly showBanner = computed(() => !this.url().startsWith('/work') && !this.ui.firstRun());
  readonly counts = this.work.counts;
  readonly total = computed(() => this.fleet.workers().length);
  readonly healthy = computed(() => this.socket.state() === 'connected' && this.ui.onlineCount() > 0);
  readonly phone = phoneSignal();

  readonly fleetState = computed(() => {
    const p = this.control.pause();
    if (p.paused) {
      const by = p.paused_by ? ` by ${p.paused_by === this.auth.user() ? 'you' : this.people.nameOf(p.paused_by)}` : '';
      const at = shortWhen(p.paused_at);
      return `FLEET: PAUSED${by}${at ? ` ${at}` : ''}`;
    }
    const n = this.fleet.workers().length;
    if (this.ui.fleetLoaded() && n === 0) return 'FLEET: no machines yet';
    return 'FLEET: RUNNING';
  });

  constructor() {
    const doc = inject(DOCUMENT);
    const onKey = (ev: KeyboardEvent) => {
      const side = panelForKey(ev, this.apple);
      if (side) {
        // Only a panel the view has and the window is wide enough to show (as its button);
        // otherwise the key falls through (Plan's ⌘B switches board and list).
        const p = VIEW_PANELS[this.view()]?.[side];
        if (!p || doc.defaultView?.matchMedia?.(PANEL_MIN_WIDTH[p.min]).matches !== true) return;
        ev.preventDefault();
        this.ui.togglePanel(this.view(), side);
        return;
      }
      const view = viewForKey(ev);
      if (!view) return;
      ev.preventDefault();
      void this.router.navigate(['/', view]);
    };
    doc.addEventListener('keydown', onKey);
    const destroy = inject(DestroyRef);
    destroy.onDestroy(() => doc.removeEventListener('keydown', onKey));
    // The desktop app centers the window's buttons in this header.
    afterNextRender(() => {
      const el = this.header()?.nativeElement;
      if (el && this.host.titleBar()) destroy.onDestroy(this.host.observeTitleBar(el));
      const maxBtn = this.winMaxBtn()?.nativeElement;
      if (el && maxBtn && this.host.windowControls) destroy.onDestroy(this.host.observeMaxButton(maxBtn, el));
    });
  }
}
