import { useInRouter, useLocation } from '@solidjs/router';
import { For, Show, createMemo, onSettled } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useApp } from '../core/app-context';
import { fromTextField } from '../core/state/questions-logic';
import { PauseEverything, PausedBanner, shortWhen } from '../features/control/PauseEverything';
import { UpdateBanner } from '../features/update/UpdateBanner';
import { ariaShortcut, isApplePlatform, shortcutLabel } from '../layout/hotkey.service';
import { Contained } from '../shared/Contained';
import { Icon } from '../shared/Icon';
import { Tooltip } from '../shared/Tooltip';
import { usePhoneSignal } from './media';
import { VIEWS } from './nav-views';
import { type PanelSide, VIEW_PANELS } from './view-ui.store';
import { FleetStrip } from './work/FleetStrip';
import './ViewShell.css';
import { useAppNavigate } from './use-app-navigate';

/** Keys 1–6 switch views unless the user is typing or a dialog is open. */
export function viewForKey(
  ev: Pick<
    KeyboardEvent,
    'key' | 'metaKey' | 'ctrlKey' | 'altKey' | 'shiftKey' | 'target' | 'defaultPrevented'
  >,
): string | null {
  if (ev.metaKey || ev.ctrlKey || ev.altKey || ev.shiftKey || ev.defaultPrevented) return null;
  if (fromTextField(ev.target)) return null;
  const el = ev.target as HTMLElement | null;
  if (el?.closest?.('dialog[open], [aria-modal="true"], [role="dialog"], .xterm')) return null;
  return VIEWS.find((v) => v.key === ev.key)?.id ?? null;
}

/**
 * VS Code's side bar keys: ⌘B toggles the left panel and ⌥⌘B the right one (Ctrl+B and
 * Ctrl+Alt+B off Apple systems). They work while typing, but not in a dialog, and off
 * Apple systems not in a terminal, where Ctrl+B belongs to the shell (tmux's prefix).
 */
export function panelForKey(
  ev: Pick<
    KeyboardEvent,
    'key' | 'code' | 'metaKey' | 'ctrlKey' | 'altKey' | 'shiftKey' | 'target' | 'defaultPrevented'
  >,
  apple: boolean,
): PanelSide | null {
  if (ev.defaultPrevented || ev.shiftKey) return null;
  if (apple ? !ev.metaKey || ev.ctrlKey : !ev.ctrlKey || ev.metaKey) return null;
  const k = ev.key.toLowerCase();
  // Option changes the character on a Mac (⌥B is "∫"), so fall back to the physical key.
  if (k !== 'b' && !(ev.altKey && ev.code === 'KeyB' && !/^[a-z]$/.test(k))) return null;
  const el = ev.target as HTMLElement | null;
  if (
    el?.closest?.(
      apple
        ? 'dialog[open], [aria-modal="true"], [role="dialog"]'
        : 'dialog[open], [aria-modal="true"], [role="dialog"], .xterm',
    )
  ) {
    return null;
  }
  return ev.altKey ? 'right' : 'left';
}

/** The narrowest width each panel breakpoint shows at (Tailwind's md and lg). */
const PANEL_MIN_WIDTH = { md: '(min-width: 768px)', lg: '(min-width: 1024px)' } as const;

export interface ViewShellProps {
  children?: JSX.Element;
}

/**
 * The frame around every desktop view, laid out like VS Code: the top bar (Syre mark,
 * search, decisions count, fleet state, Pause all; the desktop app's title bar), the
 * left-most Nav Bar for views 1 Work / 2 Plan / 3 Ship / 4 Fleet / 5 Observe (keys 1–5) with
 * Settings at its foot, and the full-width status bar (connection, machines, usage).
 */
export function ViewShell(props: ViewShellProps) {
  const app = useApp();
  const inRouter = useInRouter();
  const location = inRouter ? useLocation() : null;
  const navigateTo = useAppNavigate();
  const phone = usePhoneSignal();

  let headerEl: HTMLElement | undefined;
  let winMaxBtnEl: HTMLButtonElement | undefined;

  const apple = isApplePlatform();
  const paletteShortcut = shortcutLabel('k', false, apple);

  const pathname = createMemo(() =>
    location ? location.pathname : typeof window !== 'undefined' ? window.location.pathname : '/work',
  );
  const view = createMemo(() => pathname().split(/[/?#]/)[1] ?? '');

  /** Show the Syre mark + title in the overlay titlebar on Windows and Linux (not macOS or non-CSD Linux). */
  const showTitleBarBrand = createMemo(() => {
    const p = app.host.info?.platform;
    return app.host.titleBar() !== null && (p === 'windows' || p === 'linux');
  });

  /** Room for the window's buttons when the desktop app's title bar is this header. */
  const titleBarInset = createMemo(() => {
    const t = app.host.titleBar();
    return t && !t.fullScreen && t.insetLeft > 0 ? t.insetLeft : null;
  });

  const titleBarInsetRight = createMemo(() => {
    const t = app.host.titleBar();
    return t && !t.fullScreen && t.insetRight > 0 ? t.insetRight : null;
  });

  const layoutButtons = createMemo(() => {
    const v = view();
    const panels = VIEW_PANELS[v] ?? {};
    return (['left', 'right'] as const).flatMap((side) => {
      const p = panels[side];
      const cls = p?.min === 'lg' ? 'hidden lg:inline-flex' : '';
      const alt = side === 'right';
      const keys = shortcutLabel('b', alt, apple);
      const aria = ariaShortcut('b', alt, apple);
      return p ? [{ side, label: p.label, cls, keys, aria, open: app.ui.panelOpen(v, side) }] : [];
    });
  });

  const showBanner = createMemo(() => !pathname().startsWith('/work') && !app.ui.firstRun());
  const counts = () => app.work.counts();
  const total = createMemo(() => app.fleet.workers().length);
  const linked = createMemo(() => app.socket.state() === 'connected');

  const fleetState = createMemo(() => {
    const p = app.control.pause();
    if (p.paused) {
      const by = p.paused_by
        ? ` by ${p.paused_by === app.auth.user() ? 'you' : app.people.nameOf(p.paused_by)}`
        : '';
      const at = shortWhen(p.paused_at);
      return `FLEET: PAUSED${by}${at ? ` ${at}` : ''}`;
    }
    const n = app.fleet.workers().length;
    if (app.ui.fleetLoaded() && n === 0) return 'FLEET: no machines yet';
    return 'FLEET: RUNNING';
  });


  onSettled(() => {
    if (typeof document === 'undefined') return;
    const onKey = (ev: KeyboardEvent) => {
      const side = panelForKey(ev, apple);
      if (side) {
        const v = view();
        const p = VIEW_PANELS[v]?.[side];
        if (!p || document.defaultView?.matchMedia?.(PANEL_MIN_WIDTH[p.min]).matches !== true) {
          return;
        }
        ev.preventDefault();
        app.ui.togglePanel(v, side);
        return;
      }
      const targetView = viewForKey(ev);
      if (!targetView) return;
      ev.preventDefault();
      navigateTo(`/${targetView}`);
    };
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  });

  onSettled(() => {
    if (!headerEl || !app.host.titleBar()) return;
    return app.host.observeTitleBar(headerEl);
  });

  onSettled(() => {
    if (!headerEl || !winMaxBtnEl || !app.host.windowControls) return;
    return app.host.observeMaxButton(winMaxBtnEl, headerEl);
  });

  return (
    <div class="flex flex-col h-full min-h-0">
      <header
        ref={headerEl}
        class={[
          'flex items-center gap-2 md:gap-4 h-12 px-3 md:px-4 shrink-0 bg-[var(--sy-bg-chrome)] border-b border-[var(--sy-hairline)]',
          { '!pr-0': app.host.windowControls },
        ]}
        data-testid="view-header"
        data-sy-titlebar={app.host.titleBar() ? '' : undefined}
        style={{
          'padding-left': titleBarInset() != null ? `${titleBarInset()}px` : undefined,
          'padding-right': titleBarInsetRight() != null ? `${titleBarInsetRight()}px` : undefined,
        }}
      >
        <div
          class={[
            'flex items-center gap-1.5 shrink-0',
            { 'md:hidden': app.host.isDesktopApp && !showTitleBarBrand() },
          ]}
        >
          <a
            href="/work"
            class="sy-focusable sy-hit flex items-center gap-2 rounded-[var(--sy-radius-sm)] px-1"
            aria-label="Syre home"
          >
            <Show when={!app.host.isDesktopApp || showTitleBarBrand()}>
              <img src="/logo.svg" width={22} height={22} alt="" />
            </Show>
            {/* Below md the status bar is hidden, so the connection mark stays here. */}
            <span
              class={[
                'md:hidden inline-flex',
                {
                  'text-[var(--sy-text-secondary)]': linked() && app.ui.onlineCount() > 0,
                  'text-[var(--sy-text-muted)]': linked() && app.ui.onlineCount() === 0,
                  'text-[var(--sy-amber)]': !linked(),
                },
              ]}
              aria-hidden="true"
            >
              <Icon name={linked() ? 'connected' : 'disconnected'} size={14} />
            </span>
          </a>
          <Show when={showTitleBarBrand()}>
            <span
              class="fs-13 font-medium text-[var(--sy-text)] tracking-tight select-none"
              data-testid="titlebar-title"
            >
              Syre
            </span>
          </Show>
        </div>

        <Show when={phone()}>
          <a href="/inbox" class="sy-btn sy-btn-sm !h-[44px]" data-testid="back-to-inbox">
            <span class="inline-flex rotate-180">
              <Icon name="chevron-right" size={12} />
            </span>
            Inbox
          </a>
        </Show>

        <div class="flex-1 hidden md:flex justify-center min-w-0">
          <button
            type="button"
            class="sy-focusable flex items-center gap-2 w-full max-w-[380px] h-8 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] px-3 fs-12.5 text-[var(--sy-text-muted)] hover:bg-[var(--sy-surface-2)]"
            data-testid="open-palette"
            aria-keyshortcuts={ariaShortcut('k', false, apple)}
            onClick={() => app.ui.paletteOpen.set(true)}
          >
            <span class="sy-kbd">{paletteShortcut}</span>
            <span class="truncate">Search work, machines, or run a command</span>
          </button>
        </div>
        <span class="flex-1 md:hidden" />

        <Show when={app.decisions.count() > 0}>
          <Tooltip text="Go through pending decisions: questions, requests, overrides, vetoes and reviews">
            <button
              type="button"
              onClick={() => app.decisions.open()}
              class={[
                'sy-chip sy-chip-amber min-h-8',
                {
                  'sy-dec-arrived': app.decisions.pillAttention() === 'arrived',
                  'sy-dec-escalated': app.decisions.pillAttention() === 'escalated',
                },
              ]}
              data-attention={app.decisions.pillAttention() ?? undefined}
              data-testid="decisions-count"
              aria-label={`${app.decisions.count()} pending decisions`}
            >
              <Icon name="bell" size={13} />
              <span class="font-mono-ide font-semibold">{app.decisions.count()}</span>
              <span class="hidden lg:inline">decisions</span>
            </button>
          </Tooltip>
        </Show>

        <span
          class={[
            'hidden sm:inline font-mono-ide fs-11.5',
            {
              'text-[var(--sy-violet)]': app.control.paused(),
              'text-[var(--sy-text-muted)]': !app.control.paused(),
            },
          ]}
          data-testid="fleet-state"
        >
          {fleetState()}
        </span>

        <Show when={!app.ui.firstRun()}>
          <PauseEverything />
        </Show>

        <Show when={layoutButtons().length > 0}>
          <div
            role="group"
            aria-label="Layout"
            class="hidden md:flex items-center gap-0.5"
            data-testid="layout-buttons"
          >
            <For each={layoutButtons()} keyed={(b) => b.side}>
              {(b) => (
                <Tooltip text={`${b().open ? 'Hide ' : 'Show '}${b().label} (${b().keys})`}>
                  <button
                    type="button"
                    class={['sy-icon-btn sy-layout-btn', b().cls]}
                    aria-label={`${b().label} panel`}
                    aria-pressed={b().open ? 'true' : 'false'}
                    data-panel={b().side}
                    aria-keyshortcuts={b().aria}
                    onClick={() => app.ui.togglePanel(view(), b().side)}
                  >
                    <Icon name={`sidebar-${b().side}${b().open ? '-on' : ''}`} size={16} />
                  </button>
                </Tooltip>
              )}
            </For>
          </div>
        </Show>

        {/* md and up: Settings is at the foot of the Nav Bar. */}
        <Tooltip text="Settings">
          <button
            type="button"
            class="sy-icon-btn md:hidden"
            aria-label="Settings"
            onClick={() => app.ui.settingsOpen.set(true)}
          >
            <Icon name="settings" size={16} />
          </button>
        </Tooltip>

        <Show when={app.host.windowControls}>
          <div class="flex items-stretch h-full shrink-0 ml-1" data-testid="win-controls">
            <button
              type="button"
              class="sy-win-btn"
              aria-label="Minimize"
              onClick={() => app.host.minimizeWindow()}
            >
              <svg width="10" height="10" viewBox="0 0 10 10" fill="none" aria-hidden="true">
                <path d="M1 5h8" stroke="currentColor" stroke-width="1" />
              </svg>
            </button>
            <button
              ref={winMaxBtnEl}
              type="button"
              class="sy-win-btn sy-win-max"
              aria-label={app.host.maximized() ? 'Restore' : 'Maximize'}
              onClick={() => app.host.maximizeWindow()}
            >
              <Show
                when={app.host.maximized()}
                fallback={
                  <svg width="10" height="10" viewBox="0 0 10 10" fill="none" aria-hidden="true">
                    <rect x="1.5" y="1.5" width="7" height="7" stroke="currentColor" stroke-width="1" />
                  </svg>
                }
              >
                <svg width="10" height="10" viewBox="0 0 10 10" fill="none" aria-hidden="true">
                  <rect x="1.5" y="3" width="5.5" height="5.5" stroke="currentColor" stroke-width="1" />
                  <path d="M3 3V1.5h5.5V7H7" stroke="currentColor" stroke-width="1" />
                </svg>
              </Show>
            </button>
            <button
              type="button"
              class="sy-win-btn sy-win-close"
              aria-label="Close"
              onClick={() => app.host.closeWindow()}
            >
              <svg width="10" height="10" viewBox="0 0 10 10" fill="none" aria-hidden="true">
                <path d="M1.5 1.5l7 7M8.5 1.5l-7 7" stroke="currentColor" stroke-width="1.1" />
              </svg>
            </button>
          </div>
        </Show>
      </header>

      <div class="flex flex-1 min-h-0 min-w-0">
        <nav
          aria-label="Views"
          class="hidden md:flex flex-col items-center w-12 shrink-0 bg-[var(--sy-bg-chrome)] border-r border-[var(--sy-hairline)] select-none"
          data-testid="nav-bar"
        >
          <For each={VIEWS}>
            {(v) => {
              const active = () => view() === v.id;
              return (
                <Tooltip text={`${v.label} (${v.key})`} placement="right">
                  <a
                    href={`/${v.id}`}
                    aria-label={v.label}
                    aria-current={active() ? 'page' : undefined}
                    aria-keyshortcuts={v.key}
                    data-view={v.id}
                    class={['sy-nav-item', { 'sy-nav-active': active() }]}
                  >
                    <Icon name={v.icon} size={24} />
                  </a>
                </Tooltip>
              );
            }}
          </For>
          <Tooltip text="Settings" placement="right" triggerClass="mt-auto">
            <button
              type="button"
              class="sy-nav-item"
              aria-label="Settings"
              data-testid="nav-settings"
              onClick={() => app.ui.settingsOpen.set(true)}
            >
              <Icon name="settings" size={22} />
            </button>
          </Tooltip>
        </nav>

        <div class="flex flex-col flex-1 min-w-0 min-h-0">
          <PausedBanner />
          <UpdateBanner />

          <Show when={showBanner()}>
            <div
              class={[
                'flex flex-wrap items-center gap-x-3.5 gap-y-1 px-4 py-1.5 fs-12.5 shrink-0 border-b border-[var(--sy-hairline)]',
                { 'bg-[var(--sy-amber-soft)]': app.decisions.count() > 0 },
              ]}
              data-testid="status-banner"
              role="status"
            >
              <Show
                when={app.decisions.count() > 0}
                fallback={<span class="text-[var(--sy-text-secondary)]">No pending decisions</span>}
              >
                <button
                  type="button"
                  class="sy-hit font-semibold text-[var(--sy-text)] hover:underline cursor-pointer"
                  onClick={() => app.decisions.open()}
                >
                  ▲ {app.decisions.count()} decision{app.decisions.count() === 1 ? '' : 's'}
                </button>
              </Show>
              <span>{counts().working} working</span>
              <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                ·
              </span>
              <span>{counts().queued} queued</span>
              <Show when={counts().review}>
                <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                  ·
                </span>
                <span>{counts().review} ready for review</span>
              </Show>
              <Show when={counts().held}>
                <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                  ·
                </span>
                <span>{counts().held} held or suspended</span>
              </Show>
              <span class="text-[var(--sy-text-muted)]" aria-hidden="true">
                ·
              </span>
              <span>
                fleet {app.ui.onlineCount()}/{total()} up
              </span>
            </div>
          </Show>

          <div class="flex-1 min-h-0 relative">{props.children}</div>
        </div>
      </div>

      <Contained name="The fleet strip" inline>
        <FleetStrip />
      </Contained>
    </div>
  );
}

export default ViewShell;
