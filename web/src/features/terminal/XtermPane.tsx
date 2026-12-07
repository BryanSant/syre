import { For, Match, Show, Switch, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { FitAddon } from '@xterm/addon-fit';
import type { WebglAddon } from '@xterm/addon-webgl';
import type { Terminal } from '@xterm/xterm';
import { useApp } from '../../core/app-context';
import { causeLine } from '../../core/models/control.models';
import { FRAME_PTY_DATA, FRAME_PTY_SNAPSHOT, type Task } from '../../core/models/syre.models';
import { isApplePlatform, resolveHotkey } from '../../layout/hotkey.service';
import type { ContextMenuEntry, ContextMenuProvider } from '../../shared/context-menu/context-menu.models';
import { useContextMenu } from '../../shared/context-menu/context-menu-ref';
import { Icon } from '../../shared/Icon';
import { Tooltip } from '../../shared/Tooltip';
import {
  EMPTY_PAGER_VIEW,
  type PagerView,
  TerminalPager,
  UNPAGED_SCROLLBACK,
  posFromThumb,
  thumbGeometry,
} from './terminal-pager';
import './XtermPane.css';

export const DEFAULT_TERMINAL_FONT_SIZE = 13;

export const TERMINAL_FONT_FAMILY =
  '"JetBrainsMono Nerd Font Mono", "JetBrainsMono Nerd Font", "JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace';

export const TERMINAL_FONT_WEIGHT = 300;
export const TERMINAL_FONT_WEIGHT_BOLD = 600;

/** Settings allow 10-24px; anything else (unset, corrupt) falls back to the default. */
export function clampFontSize(size: number | undefined): number {
  return typeof size === 'number' && size >= 10 && size <= 24 ? size : DEFAULT_TERMINAL_FONT_SIZE;
}

/** Cmd+F, or Ctrl+Shift+F (Ctrl+F alone is the shell's forward-char). */
function isFindKey(ev: KeyboardEvent): boolean {
  const f = ev.key === 'f' || ev.key === 'F';
  return f && ((ev.metaKey && !ev.ctrlKey) || (ev.ctrlKey && ev.shiftKey));
}

const DARK_THEME = {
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

const LIGHT_THEME = {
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

const TASK_SUSPENDABLE = new Set(['running', 'waiting_input', 'idle', 'assigned']);
const TASK_ACTIVE = new Set(['queued', 'assigned', 'running', 'waiting_input', 'idle', 'suspended']);

export interface XtermPaneProps {
  taskId: string;
  /** Optional worker ID for non-task PTYs (e.g. login handover). */
  workerId?: string;
  /** Whether this terminal tab is currently visible (controls WebGL lifecycle & refit). Default: true. */
  visible?: boolean;
  /** Embedded login/modal PTY: always interactive, no header or outer frame. */
  embedded?: boolean;
  /** No frame header (e.g. Wall tile); Take Control still applies. */
  bare?: boolean;
  /** Optional custom session intervention controls renderer for the header. */
  renderSessionControls?: (task: Task) => JSX.Element;
  class?: string;
}

/**
 * Lazy-loaded xterm.js terminal pane with WebGL acceleration (with automatic DOM fallback),
 * infinite worker-backed scrollback paging (`TerminalPager`), unified scrollbar, find-in-scrollback,
 * read-only vs interactive toggle, and complete unmount cleanup.
 *
 * `@xterm/xterm` and its addons/CSS are dynamically imported inside `onSettled` so they
 * never land in the initial application bundle.
 */
export function XtermPane(props: XtermPaneProps) {
  const app = useApp();
  const findShortcut = isApplePlatform() ? '⌘F' : 'Ctrl+Shift+F';

  let termHostEl: HTMLDivElement | undefined;
  let historyEl: HTMLDivElement | undefined;
  let findInputEl: HTMLInputElement | undefined;

  let term: Terminal | null = null;
  let webgl: WebglAddon | null = null;
  let WebglCtor: (new () => WebglAddon) | null = null;
  let fitAddon: FitAddon | null = null;
  let pager: TerminalPager | null = null;
  let resizeObserver: ResizeObserver | null = null;
  let resizeDebounce: ReturnType<typeof setTimeout> | null = null;
  let toastTimer: ReturnType<typeof setTimeout> | null = null;
  let savedTimer: ReturnType<typeof setTimeout> | null = null;
  let unsubPty: (() => void) | null = null;
  let searched = '';
  let matchIndex = -1;
  let drag: { startY: number; startTop: number } | null = null;
  let currentTaskId = '';
  let currentInteractive = false;

  const [termReady, setTermReady] = createSignal<Terminal | null>(null);
  const [pagerRef, setPagerRef] = createSignal<TerminalPager | null>(null);
  const [trackPx, setTrackPx] = createSignal(0);
  const [rowPx, setRowPx] = createSignal(16);
  const [screenInset, setScreenInset] = createSignal({ top: 0, left: 0 });
  const [findOpen, setFindOpen] = createSignal(false);
  const [findQuery, setFindQuery] = createSignal('');
  const [findLabel, setFindLabel] = createSignal('');
  const [saved, setSaved] = createSignal(false);
  const [saving, setSaving] = createSignal(false);
  const [readOnlyToast, setReadOnlyToast] = createSignal(false);

  const visible = createMemo(() => props.visible ?? true);
  const embedded = createMemo(() => !!props.embedded);
  const bare = createMemo(() => !!props.bare);
  const framed = createMemo(() => !embedded() && !bare());

  const pv = createMemo<PagerView>(() => pagerRef()?.state() ?? EMPTY_PAGER_VIEW);
  const pagedRail = createMemo(() => pv().enabled && !pv().alt);
  const thumb = createMemo(() => {
    const v = pv();
    return thumbGeometry(v.total, v.rows, v.pos, trackPx());
  });
  const fontPx = createMemo(() => clampFontSize(app.fleet.settings().terminal_font_size));

  const task = createMemo(() => app.fleet.tasksById()[props.taskId]);
  const worker = createMemo(() => {
    const wid = props.workerId || task()?.worker_id;
    return wid ? app.fleet.workersById()[wid] : undefined;
  });

  /** PowerShell and other Windows shells assume a dark terminal background. */
  const darkTheme = createMemo(
    () => app.theme.isDark() || worker()?.os?.toLowerCase() === 'windows',
  );

  const displayAgent = createMemo(() => {
    switch (task()?.agent) {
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
        return task()?.agent || 'Terminal';
    }
  });

  const interactiveMode = createMemo(() => {
    if (embedded()) return true;
    return app.takenControl.isInteractive(props.taskId);
  });

  const hold = createMemo(() => app.control.sessionHold(props.taskId));
  const causeText = createMemo(() => {
    const t = task();
    return t?.cause ? causeLine(t.status, t.cause) : '';
  });

  const disableWebgl = () => {
    const w = webgl;
    webgl = null;
    try {
      w?.dispose();
    } catch {
      // already disposed
    }
  };

  const enableWebgl = (t: Terminal) => {
    if (webgl || !WebglCtor) return;
    try {
      const addon = new WebglCtor();
      addon.onContextLoss(() => disableWebgl());
      t.loadAddon(addon);
      webgl = addon;
    } catch {
      // No WebGL or context limit reached: gracefully fall back to DOM renderer.
    }
  };

  const fitAndNotify = () => {
    if (!fitAddon || !term) return;
    try {
      fitAddon.fit();
      const cols = term.cols;
      const rows = term.rows;
      setTrackPx(termHostEl?.clientHeight ?? 0);
      const host = termHostEl?.getBoundingClientRect();
      const screen = term.element?.querySelector('.xterm-screen')?.getBoundingClientRect();
      if (host && screen) setScreenInset({ top: screen.top - host.top, left: screen.left - host.left });
      if (pager) {
        setRowPx(pager.rowHeight());
        pager.refresh();
      }
      if (cols > 0 && rows > 0) {
        app.socket.sendPtyResize(props.taskId, cols, rows);
      }
    } catch {
      // Ignore while hidden
    }
  };

  const showReadOnlyToast = () => {
    setReadOnlyToast(true);
    if (toastTimer !== null) clearTimeout(toastTimer);
    toastTimer = setTimeout(() => {
      toastTimer = null;
      setReadOnlyToast(false);
    }, 3200);
  };

  const toggleInteractive = () => {
    app.takenControl.toggleInteractiveMode(props.taskId);
    setReadOnlyToast(false);
    const nowInteractive = app.takenControl.isInteractive(props.taskId);
    app.api.setTaskControl(props.taskId, nowInteractive).catch(() => undefined);
    if (nowInteractive) {
      term?.focus();
    }
  };

  const sendKey = (seq: string) => {
    if (!currentInteractive) return;
    app.socket.sendPtyStdin(currentTaskId, seq);
  };

  const openFind = () => {
    setFindOpen(true);
    setTimeout(() => {
      findInputEl?.focus();
      findInputEl?.select();
    });
  };

  const closeFind = () => {
    setFindOpen(false);
    setFindLabel('');
    searched = '';
    matchIndex = -1;
    if (pv().mode !== 'history') term?.focus();
  };

  const toLive = () => {
    pager?.toLive();
    term?.focus();
  };

  const jumpToStart = () => {
    pager?.jumpToStart();
    setTimeout(() => historyEl?.focus({ preventScroll: true }));
  };

  const saveSession = async () => {
    if (saving()) return;
    setSaving(true);
    try {
      const res = await app.api.saveTask(props.taskId);
      setSaved(true);
      if (savedTimer !== null) clearTimeout(savedTimer);
      savedTimer = setTimeout(() => {
        savedTimer = null;
        setSaved(false);
      }, 1500);
      app.toast.showSessionSaved(res);
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Could not save session';
      app.toast.showError('Could not save session', msg);
    } finally {
      setSaving(false);
    }
  };

  // Lazily load @xterm/xterm, CSS, and addons once mounted.
  onSettled(() => {
    let disposed = false;

    void (async () => {
      const [xtermMod, fitMod, webLinksMod, webglMod] = await Promise.all([
        import('@xterm/xterm'),
        import('@xterm/addon-fit'),
        import('@xterm/addon-web-links'),
        import('@xterm/addon-webgl').catch(() => null),
        import('@xterm/xterm/css/xterm.css'),
      ]);
      if (disposed || !termHostEl) return;

      WebglCtor = webglMod?.WebglAddon ?? null;

      const t = new xtermMod.Terminal({
        cursorBlink: true,
        fontSize: clampFontSize(app.fleet.settings().terminal_font_size),
        lineHeight: 1.25,
        fontWeight: TERMINAL_FONT_WEIGHT,
        fontWeightBold: TERMINAL_FONT_WEIGHT_BOLD,
        fontFamily: TERMINAL_FONT_FAMILY,
        theme: darkTheme() ? DARK_THEME : LIGHT_THEME,
        scrollback: UNPAGED_SCROLLBACK,
      });

      const fit = new fitMod.FitAddon();
      t.loadAddon(fit);
      t.loadAddon(new webLinksMod.WebLinksAddon());
      t.open(termHostEl);

      term = t;
      fitAddon = fit;
      try {
        fit.fit();
      } catch {
        // Ignore if container is hidden at mount time
      }

      const p = new TerminalPager(t, (q) => app.api.terminalScrollback(currentTaskId, q));
      pager = p;
      setPagerRef(p);

      t.attachCustomWheelEventHandler((ev) => p.onXtermWheel(ev));
      t.attachCustomKeyEventHandler((ev) => {
        if (ev.type === 'keydown' && isFindKey(ev)) {
          ev.preventDefault();
          openFind();
          return false;
        }
        if (ev.type === 'keydown') {
          const hk = resolveHotkey(ev);
          if (hk && hk.kind !== 'escape') return false;
        }
        return true;
      });
      t.onScroll(() => {
        p.prefetchNearTop();
        p.queueRefresh();
      });
      t.onResize(() => p.queueRefresh());
      t.buffer.onBufferChange(() => p.queueRefresh());

      document.fonts
        ?.load(`${TERMINAL_FONT_WEIGHT} ${t.options.fontSize}px "JetBrains Mono"`)
        .then(() => {
          if (!disposed && term === t) {
            t.clearTextureAtlas();
            t.refresh(0, t.rows - 1);
          }
        })
        .catch(() => undefined);

      t.onData((data) => {
        if (!currentInteractive) {
          showReadOnlyToast();
          return;
        }
        app.socket.sendPtyStdin(currentTaskId, data);
      });

      if (typeof ResizeObserver !== 'undefined') {
        resizeObserver = new ResizeObserver(() => {
          if (resizeDebounce !== null) clearTimeout(resizeDebounce);
          resizeDebounce = setTimeout(() => {
            resizeDebounce = null;
            fitAndNotify();
          }, 100);
        });
        resizeObserver.observe(termHostEl);
      }

      setTermReady(t);
    })();

    return () => {
      disposed = true;
      if (toastTimer !== null) {
        clearTimeout(toastTimer);
        toastTimer = null;
      }
      if (savedTimer !== null) {
        clearTimeout(savedTimer);
        savedTimer = null;
      }
      if (resizeDebounce !== null) {
        clearTimeout(resizeDebounce);
        resizeDebounce = null;
      }
      resizeObserver?.disconnect();
      resizeObserver = null;
      unsubPty?.();
      unsubPty = null;
      disableWebgl();
      term?.dispose();
      term = null;
      fitAddon = null;
      pager = null;
      setPagerRef(null);
      setTermReady(null);
    };
  });

  // Keep imperative mirrors synced for xterm/clipboard callbacks
  createEffect(
    () => ({ id: props.taskId, interactive: interactiveMode() }),
    ({ id, interactive }) => {
      currentTaskId = id;
      currentInteractive = interactive;
    },
  );

  // Theme sync
  createEffect(
    () => ({ t: termReady(), dark: darkTheme() }),
    ({ t, dark }) => {
      if (t) t.options.theme = dark ? DARK_THEME : LIGHT_THEME;
    },
  );

  // WebGL context lifecycle tied to visibility
  createEffect(
    () => ({ t: termReady(), vis: visible() }),
    ({ t, vis }) => {
      if (!t) return;
      if (vis) {
        enableWebgl(t);
        const timer = setTimeout(() => fitAndNotify(), 25);
        return () => clearTimeout(timer);
      }
      disableWebgl();
    },
  );

  // Font size sync
  createEffect(
    () => ({ t: termReady(), fs: fontPx() }),
    ({ t, fs }) => {
      if (t && t.options.fontSize !== fs) {
        t.options.fontSize = fs;
        fitAndNotify();
      }
    },
  );

  // (Re)bind PTY stream whenever taskId or terminal readiness changes
  createEffect(
    () => ({ t: termReady(), id: props.taskId }),
    ({ t, id }) => {
      if (!t) return;
      unsubPty?.();
      unsubPty = null;
      t.reset();
      pager?.onSnapshot();
      if (!id) return;
      unsubPty = app.socket.subscribePty(id, (ev) => {
        if (ev.frameType === FRAME_PTY_SNAPSHOT) {
          t.reset();
          pager?.onSnapshot(ev.startLine, ev.firstLine);
          if (ev.data.byteLength > 0) {
            t.write(ev.data, pager?.written(ev.data));
          }
        } else if (ev.frameType === FRAME_PTY_DATA) {
          t.write(ev.data, pager?.written(ev.data));
        }
      });
      fitAndNotify();
      return () => {
        unsubPty?.();
        unsubPty = null;
      };
    },
  );

  const onHistoryWheel = (ev: WheelEvent) => {
    ev.preventDefault();
    pager?.wheel(ev);
  };

  const onHistoryKey = (ev: KeyboardEvent) => {
    if (!pager) return;
    const rows = pv().rows;
    const nav: Record<string, () => void> = {
      PageUp: () => pager?.scrollBy(-rows),
      PageDown: () => pager?.scrollBy(rows),
      ArrowUp: () => pager?.scrollBy(-1),
      ArrowDown: () => pager?.scrollBy(1),
      Home: () => pager?.jumpToStart(),
      End: () => toLive(),
      Escape: () => toLive(),
    };
    if (nav[ev.key]) {
      ev.preventDefault();
      nav[ev.key]();
      return;
    }
    if (isFindKey(ev)) {
      ev.preventDefault();
      openFind();
      return;
    }
    if (ev.metaKey || ev.ctrlKey || ev.altKey || ev.key.length !== 1) return;
    toLive();
  };

  const onRailDown = (ev: PointerEvent) => {
    if (ev.target !== ev.currentTarget) return;
    ev.preventDefault();
    const rect = (ev.currentTarget as HTMLElement).getBoundingClientRect();
    const t = thumb();
    const y = ev.clientY - rect.top;
    const rows = pv().rows;
    if (y < t.top) pager?.scrollBy(-rows);
    else if (y > t.top + t.height) pager?.scrollBy(rows);
  };

  const onThumbDown = (ev: PointerEvent) => {
    ev.preventDefault();
    ev.stopPropagation();
    const el = ev.currentTarget as HTMLElement;
    el.setPointerCapture?.(ev.pointerId);
    drag = { startY: ev.clientY, startTop: thumb().top };
    const move = (e: PointerEvent) => {
      if (!drag) return;
      const v = pv();
      const t = thumb();
      const top = drag.startTop + (e.clientY - drag.startY);
      pager?.scrollTo(posFromThumb(top, v.total, v.rows, trackPx(), t.height));
    };
    const up = () => {
      drag = null;
      el.removeEventListener('pointermove', move);
      el.removeEventListener('pointerup', up);
      el.removeEventListener('pointercancel', up);
    };
    el.addEventListener('pointermove', move);
    el.addEventListener('pointerup', up);
    el.addEventListener('pointercancel', up);
  };

  const onFindKey = async (ev: KeyboardEvent) => {
    if (ev.key === 'Escape') {
      ev.preventDefault();
      closeFind();
      return;
    }
    if (ev.key !== 'Enter') return;
    ev.preventDefault();
    const q = findQuery().trim();
    if (!pager || !q) return;
    if (q !== searched) {
      searched = q;
      setFindLabel('…');
      const n = await pager.search(q);
      matchIndex = n;
      if (n === 0) {
        setFindLabel('0/0');
        return;
      }
    }
    const n = pager.matchCount;
    if (n === 0) return;
    matchIndex = ev.shiftKey ? Math.min(n - 1, matchIndex + 1) : Math.max(0, matchIndex - 1);
    setFindLabel(`${n - matchIndex}/${n}`);
    await pager.showMatch(matchIndex);
  };

  const terminalContextMenu: ContextMenuProvider = () => {
    const selection = term?.getSelection() || window.getSelection?.()?.toString() || '';
    const interactive = interactiveMode();
    const inHistory = pv().mode === 'history';
    const items: ContextMenuEntry[] = [
      {
        id: 'term-copy',
        label: 'Copy',
        icon: 'copy',
        disabled: !selection,
        action: () => app.contextMenu.copyText(selection),
      },
      {
        id: 'term-paste',
        label: 'Paste',
        disabled: !interactive,
        action: () => {
          const ta = term?.textarea ?? null;
          term?.focus();
          app.contextMenu.pasteInto(ta, (text) => sendKey(text));
        },
      },
      {
        id: 'term-select-all',
        label: 'Select All',
        disabled: !term,
        action: () => term?.selectAll(),
      },
      { type: 'separator' },
      {
        id: 'term-find',
        label: 'Find in Scrollback',
        icon: 'search',
        action: () => openFind(),
      },
      {
        id: 'term-clear',
        label: 'Clear Terminal',
        disabled: !term || inHistory,
        action: () => term?.clear(),
      },
      {
        id: 'term-save',
        label: 'Save Scrollback',
        icon: 'save',
        disabled: saving(),
        action: () => saveSession(),
      },
    ];
    return items;
  };

  const viewportMenuRef = useContextMenu(terminalContextMenu);

  return (
    <div
      data-testid="xterm-pane"
      class={[
        'h-full w-full flex flex-col bg-[#111214]',
        {
          'p-2': framed(),
          'sy-term-dark': darkTheme(),
        },
        props.class,
      ]}
      data-term-theme={darkTheme() ? 'dark' : 'light'}
    >
      <div
        class={[
          'flex flex-col flex-1 min-h-0 w-full bg-[var(--sy-bg-canvas)] overflow-hidden transition-colors',
          {
            'rounded-lg border': framed(),
            'border-[#4a668a]':
              framed() && interactiveMode() && task()?.status !== 'waiting_input',
            'border-[#d9a043]/70': framed() && task()?.status === 'waiting_input',
            'border-[#26282e]':
              framed() && !interactiveMode() && task()?.status !== 'waiting_input',
          },
        ]}
      >
        {/* Whisper-slim Frame Header */}
        <Show when={!embedded() && !bare()}>
          <div class="h-8 flex items-center justify-between gap-2 px-3 border-b border-[#22242a] bg-[#151619] shrink-0">
            <div class="flex items-center gap-2 min-w-0 fs-12">
              <Icon name={task()?.agent || 'shell'} size={13} />
              <span class="font-medium text-[var(--sy-text)] shrink-0">{displayAgent()}</span>
              <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)] truncate">
                {task()?.effective_dir || task()?.workdir}
              </span>
              <Show when={task()?.branch}>
                {(branch) => (
                  <span class="hidden sm:inline-flex items-center gap-1 fs-11 font-mono-ide text-[var(--sy-text-muted)] shrink-0">
                    <Icon name="git-branch" size={11} />
                    {branch()}
                  </span>
                )}
              </Show>
              <Show when={task()?.model}>
                {(model) => (
                  <span class="hidden md:inline-block rounded px-1.5 py-0.5 fs-10 font-mono-ide bg-[var(--sy-raised)] text-[var(--sy-text-secondary)] shrink-0">
                    {model()}
                  </span>
                )}
              </Show>
            </div>

            <div class="flex items-center gap-1.5 shrink-0">
              <Switch>
                <Match when={task()?.status === 'waiting_input'}>
                  <span class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 fs-10 font-medium bg-[#d9a043]/15 text-[var(--sy-amber)]">
                    <span class="h-1.5 w-1.5 rounded-full bg-[#d9a043] animate-pulse" />
                    Decision
                  </span>
                </Match>
                <Match when={task()?.status === 'suspended'}>
                  <Tooltip text={causeText() || 'Processes frozen; resume to continue'}>
                    <span
                      class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 fs-10 font-medium bg-[var(--sy-violet-soft)] text-[var(--sy-violet)]"
                      data-status="suspended"
                    >
                      <Icon name="pause" size={9} />
                      {task()?.suspended_by === 'pause' ? 'Paused' : 'Suspended'}
                    </span>
                  </Tooltip>
                </Match>
                <Match
                  when={
                    task()?.status === 'completed' ||
                    task()?.status === 'failed' ||
                    task()?.status === 'canceled'
                  }
                >
                  <Tooltip text={causeText()}>
                    <span
                      class={[
                        'rounded px-1.5 py-0.5 fs-10 font-mono-ide',
                        {
                          'text-[#69b879]': task()?.status === 'completed',
                          'text-[#e05d5d]': task()?.status === 'failed',
                          'text-[#8e9098]': task()?.status === 'canceled',
                        },
                      ]}
                    >
                      {task()?.status}
                    </span>
                  </Tooltip>
                </Match>
              </Switch>

              <Show when={hold()}>
                {(h) => (
                  <Tooltip text={`${h().summary} — automatic actions are blocked until it is released`}>
                    <span
                      class="inline-flex items-center gap-1 rounded px-1.5 py-0.5 fs-10 font-medium bg-[var(--sy-amber-soft)] text-[var(--sy-amber)]"
                      data-testid="session-hold"
                    >
                      <Icon name="lock" size={9} />
                      Held
                    </span>
                  </Tooltip>
                )}
              </Show>

              <button
                type="button"
                onClick={toggleInteractive}
                class={[
                  'sy-hit inline-flex items-center gap-1.5 rounded-md px-2 py-0.5 fs-11 font-medium border transition cursor-pointer',
                  {
                    'border-[#4a668a] bg-[#4a668a]/20 text-[#d8e6f7]': interactiveMode(),
                    'border-[#2a2c33] bg-[#1d1e22] text-[#8e9098] hover:text-[#ececed]':
                      !interactiveMode(),
                  },
                ]}
              >
                <Icon name={interactiveMode() ? 'unlock' : 'lock'} size={11} />
                <span>{interactiveMode() ? 'Interactive' : 'Read-Only'}</span>
              </button>

              <Show when={task()}>
                {(t) => (
                  <Show when={t().origin !== 'external'}>
                    <Show
                      when={props.renderSessionControls}
                      fallback={
                        <span class="inline-flex items-center gap-1 shrink-0">
                          <Show when={TASK_SUSPENDABLE.has(t().status)}>
                            <Tooltip text="Freeze its processes without losing work">
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm"
                                data-testid="session-suspend"
                                disabled={app.control.isBusy(t().id)}
                                aria-label="Suspend"
                                onClick={() => void app.control.suspendTask(t().id)}
                              >
                                <Icon name="pause" size={14} />
                              </button>
                            </Tooltip>
                          </Show>
                          <Show when={t().status === 'suspended'}>
                            <Tooltip text="Continue where it was frozen">
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm text-[var(--sy-violet)]"
                                data-testid="session-resume"
                                disabled={app.control.isBusy(t().id)}
                                aria-label="Resume"
                                onClick={() => void app.control.resumeTask(t().id)}
                              >
                                <Icon name="play" size={14} />
                              </button>
                            </Tooltip>
                          </Show>
                          <Show when={TASK_ACTIVE.has(t().status)}>
                            <Tooltip text="Stop the remote process tree">
                              <button
                                type="button"
                                class="sy-btn sy-btn-sm sy-btn-danger"
                                data-testid="session-cancel"
                                disabled={app.control.isBusy(t().id)}
                                aria-label="Cancel"
                                onClick={() => void app.control.cancelTask(t().id)}
                              >
                                <Icon name="stop" size={14} />
                              </button>
                            </Tooltip>
                          </Show>
                        </span>
                      }
                    >
                      {(renderControls) => renderControls()(t())}
                    </Show>
                  </Show>
                )}
              </Show>
            </div>
          </div>
        </Show>

        {/* Subtle Read-Only Toast Hint */}
        <Show when={readOnlyToast()}>
          <div class="px-3 py-1.5 bg-[#1e1d18] border-b border-[#d9a043]/30 fs-11 text-[var(--sy-amber)] flex items-center justify-between shrink-0">
            <span>
              Read-Only observation mode — click <strong>Read-Only</strong> to take interactive control.
            </span>
            <button
              type="button"
              onClick={toggleInteractive}
              class="sy-hit underline font-medium ml-2 cursor-pointer"
            >
              Take Control
            </button>
          </div>
        </Show>

        {/* Terminal Viewport */}
        <div
          ref={viewportMenuRef}
          class="sy-term-viewport flex-1 min-h-0 w-full relative bg-[var(--sy-bg-canvas)]"
          data-testid="terminal-viewport"
          data-mode={pv().mode}
          data-buffer-lines={pv().bufferLines}
          data-history-lines={pv().history}
          data-total-lines={pv().total}
          data-cached-lines={pv().cachedLines}
          data-pos={pv().pos}
        >
          <div
            ref={(el) => {
              termHostEl = el;
            }}
            class={['absolute inset-0 overflow-hidden bg-[var(--sy-bg-canvas)]', { 'sy-paged': pagedRail() }]}
          />

          <Show when={pv().mode === 'history'}>
            <div
              ref={(el) => {
                historyEl = el;
              }}
              class="sy-history absolute inset-y-0 left-0 right-2.5 overflow-hidden bg-[var(--sy-bg-canvas)] text-[var(--sy-text)] outline-none select-text"
              tabindex={0}
              data-testid="terminal-history"
              style={{
                'font-family': TERMINAL_FONT_FAMILY,
                'font-size': `${fontPx()}px`,
                'font-weight': String(TERMINAL_FONT_WEIGHT),
                'padding-top': `${screenInset().top}px`,
                'padding-left': `${screenInset().left}px`,
              }}
              onWheel={onHistoryWheel}
              onKeyDown={onHistoryKey}
            >
              <For each={pv().view}>
                {(row) => (
                  <div
                    class={[
                      'sy-hrow',
                      {
                        'sy-hrow-loading': row.loading,
                        'sy-hrow-hit': row.line >= 0 && row.line === pv().highlight,
                      },
                    ]}
                    style={{
                      height: `${rowPx()}px`,
                      'line-height': `${rowPx()}px`,
                    }}
                    data-line={row.line}
                  >
                    <For each={row.segments}>
                      {(seg) => <span style={seg.style || undefined}>{seg.text}</span>}
                    </For>
                  </div>
                )}
              </For>
            </div>
          </Show>

          <Show when={pagedRail()}>
            <div
              class="sy-rail absolute top-0 bottom-0 right-0 w-2.5 z-10"
              data-testid="terminal-scrollbar"
              onPointerDown={onRailDown}
            >
              <div
                class="sy-thumb absolute left-0.5 right-0.5 rounded-full"
                data-testid="terminal-scroll-thumb"
                style={{
                  top: `${thumb().top}px`,
                  height: `${thumb().height}px`,
                }}
                onPointerDown={onThumbDown}
              />
            </div>
          </Show>

          <div
            class={[
              'sy-term-tools absolute top-1.5 right-4 z-20 flex items-center gap-1',
              { 'sy-term-tools-on': pv().mode === 'history' || findOpen() },
            ]}
          >
            <Show when={findOpen()}>
              <div class="flex items-center gap-1 rounded-md border border-[#2a2c33] bg-[#18191c] px-1.5 py-0.5">
                <input
                  ref={(el) => {
                    findInputEl = el;
                  }}
                  class="w-40 bg-transparent fs-11 font-mono-ide text-[var(--sy-text)] outline-none placeholder:text-[#6b6d75]"
                  placeholder="Find in scrollback"
                  data-testid="term-find-input"
                  value={findQuery()}
                  onInput={(ev) => setFindQuery(ev.currentTarget.value)}
                  onKeyDown={(ev) => void onFindKey(ev)}
                />
                <span
                  class="fs-10 font-mono-ide text-[var(--sy-text-muted)] min-w-8 text-right"
                  data-testid="term-find-count"
                >
                  {findLabel()}
                </span>
                <button
                  type="button"
                  class="sy-hit px-0.5 text-[var(--sy-text-muted)] hover:text-[var(--sy-text)] cursor-pointer"
                  onClick={closeFind}
                  aria-label="Close find"
                >
                  <Icon name="x" size={11} />
                </button>
              </div>
            </Show>

            <Tooltip text="Jump to the first line">
              <button
                type="button"
                class="sy-tool"
                data-testid="term-jump-start"
                aria-label="Jump to start"
                onClick={jumpToStart}
              >
                <Icon name="arrow-up-to-line" size={11} />
              </button>
            </Tooltip>

            <Tooltip text={`Find in the whole scrollback (${findShortcut})`}>
              <button
                type="button"
                class="sy-tool"
                data-testid="term-find-open"
                aria-label="Find in scrollback"
                onClick={openFind}
              >
                <Icon name="search" size={11} />
              </button>
            </Tooltip>

            <Tooltip
              text={saving() ? 'Saving…' : saved() ? 'Saved' : 'Save scrollback to ~/.syre/sessions'}
            >
              <button
                type="button"
                class="sy-tool"
                data-testid="term-save"
                aria-label={saved() ? 'Session saved' : 'Save scrollback'}
                disabled={saving()}
                onClick={() => void saveSession()}
              >
                <Icon name={saved() ? 'check' : 'save'} size={11} />
              </button>
            </Tooltip>

            <Show when={pv().mode === 'history'}>
              <Tooltip text="Back to live output">
                <button
                  type="button"
                  class="sy-tool"
                  data-testid="term-to-live"
                  aria-label="Back to live output"
                  onClick={toLive}
                >
                  <Icon name="arrow-down" size={11} />
                </button>
              </Tooltip>
            </Show>
          </div>
        </div>

        {/* Mobile Touch Quick-Keys (only when Interactive on < 768px) */}
        <Show when={interactiveMode()}>
          <div class="md:hidden flex items-center justify-around gap-1.5 px-2 py-1.5 border-t border-[#22242a] bg-[var(--sy-bg-chrome)] shrink-0">
            <button
              type="button"
              onClick={() => sendKey('\x03')}
              class="sy-hit flex-1 rounded bg-[var(--sy-bg-elevated)] active:bg-[#d9a043]/25 border border-[#2e3038] py-1.5 fs-11 font-mono-ide text-[var(--sy-amber)]"
            >
              Ctrl+C
            </button>
            <button
              type="button"
              onClick={() => sendKey('\x1b')}
              class="sy-hit flex-1 rounded bg-[var(--sy-bg-elevated)] active:bg-white/10 border border-[#2e3038] py-1.5 fs-11 font-mono-ide text-[var(--sy-text)]"
            >
              Esc
            </button>
            <button
              type="button"
              onClick={() => sendKey('\t')}
              class="sy-hit flex-1 rounded bg-[var(--sy-bg-elevated)] active:bg-white/10 border border-[#2e3038] py-1.5 fs-11 font-mono-ide text-[var(--sy-text)]"
            >
              Tab
            </button>
            <button
              type="button"
              onClick={() => sendKey('\r')}
              class="sy-hit flex-1 rounded bg-[#4a668a]/30 active:bg-[#4a668a]/50 border border-[#4a668a]/60 py-1.5 fs-11 font-mono-ide text-[var(--sy-text)]"
            >
              Enter
            </button>
          </div>
        </Show>
      </div>
    </div>
  );
}

export default XtermPane;
