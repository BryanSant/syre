import { For, Match, Show, Switch, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { Portal } from '@solidjs/web';
import { useApp } from '../../core/app-context';
import { Icon } from '../Icon';
import { LEAVE_MS } from '../motion/motion';
import type { ContextMenuAction, ContextMenuEntry, ContextMenuState } from './context-menu.models';

const EDGE_MARGIN = 8;
/** Length of the fade-out after the menu closes (matches `--sy-dur-exit` in styles.css). */
export const CONTEXT_MENU_LEAVE_MS = LEAVE_MS;

function enabledIndices(items: readonly ContextMenuEntry[]): number[] {
  const out: number[] = [];
  for (let i = 0; i < items.length; i++) {
    const e = items[i];
    if (e.type !== 'separator' && e.type !== 'heading' && !e.disabled) {
      out.push(i);
    }
  }
  return out;
}

/**
 * Root overlay host for Syre's custom right-click context menu.
 * Mount once at the application root. Renders the floating menu via `<Portal>`.
 */
export function ContextMenuHost() {
  const app = useApp();
  const menu = app.contextMenu;

  const [view, setView] = createSignal<ContextMenuState | null>(null);
  const [leaving, setLeaving] = createSignal(false);
  const [pos, setPos] = createSignal<{ x: number; y: number }>({ x: 0, y: 0 });
  const [activeIndex, setActiveIndex] = createSignal(-1);

  let panelEl: HTMLDivElement | undefined;
  let leaveTimer: ReturnType<typeof setTimeout> | null = null;

  const clearLeave = () => {
    if (leaveTimer !== null) {
      clearTimeout(leaveTimer);
      leaveTimer = null;
    }
    setLeaving(false);
  };

  const views = createMemo(() => {
    const st = view();
    return st ? [st] : [];
  });

  const origin = createMemo(() => {
    const st = view();
    const p = pos();
    return st ? `${st.x - p.x}px ${st.y - p.y}px` : undefined;
  });

  const opensUp = createMemo(() => {
    const st = view();
    return !!st && pos().y < st.y - 1;
  });

  const activate = (entry: ContextMenuAction) => {
    if (entry.disabled) return;
    menu.close();
    void entry.action();
  };

  // Global document contextmenu listener
  onSettled(() => {
    if (typeof document === 'undefined') return;
    const onContextMenu = (ev: MouseEvent) => {
      menu.handleContextMenu(ev);
    };
    document.addEventListener('contextmenu', onContextMenu);
    return () => {
      document.removeEventListener('contextmenu', onContextMenu);
      clearLeave();
    };
  });

  // React to menu open/close state and attach dismiss / keyboard listeners
  createEffect(
    () => menu.state(),
    (state) => {
      if (typeof document === 'undefined') return;
      const win = document.defaultView;

      if (!state) {
        if (view() !== null) {
          setLeaving(true);
          leaveTimer = setTimeout(() => {
            leaveTimer = null;
            setLeaving(false);
            setView(null);
          }, CONTEXT_MENU_LEAVE_MS);
        }
        return;
      }

      clearLeave();
      setView(state);
      setActiveIndex(-1);
      setPos({ x: state.x, y: state.y });

      // Clamp / flip inside the viewport on the next microtask/frame after panel mounts
      const clampPanel = () => {
        const panel = panelEl;
        if (!panel || !win) return;
        const rect = panel.getBoundingClientRect();
        const vw = win.innerWidth;
        const vh = win.innerHeight;
        let x = state.x;
        let y = state.y;
        if (x + rect.width + EDGE_MARGIN > vw) {
          x = Math.max(EDGE_MARGIN, state.x - rect.width);
        }
        if (y + rect.height + EDGE_MARGIN > vh) {
          y = Math.max(EDGE_MARGIN, state.y - rect.height);
        }
        x = Math.min(Math.max(EDGE_MARGIN, x), Math.max(EDGE_MARGIN, vw - rect.width - EDGE_MARGIN));
        y = Math.min(Math.max(EDGE_MARGIN, y), Math.max(EDGE_MARGIN, vh - rect.height - EDGE_MARGIN));
        const cur = pos();
        if (cur.x !== x || cur.y !== y) {
          setPos({ x, y });
        }
      };

      const raf = typeof requestAnimationFrame === 'function' ? requestAnimationFrame(clampPanel) : null;
      if (raf === null) queueMicrotask(clampPanel);

      const onPointerDown = (ev: Event) => {
        const target = ev.target as Node | null;
        if (panelEl && target && panelEl.contains(target)) return;
        menu.close();
      };

      const onScroll = (ev: Event) => {
        const target = ev.target as Node | null;
        if (panelEl && target && panelEl.contains(target)) return;
        menu.close();
      };

      const onWindowDismiss = () => {
        menu.close();
      };

      const onKeyDown = (ev: KeyboardEvent) => {
        if (ev.key === 'Escape') {
          ev.preventDefault();
          ev.stopPropagation();
          menu.close();
          return;
        }
        const indices = enabledIndices(state.items);
        if (indices.length === 0) return;

        const curPos = indices.indexOf(activeIndex());
        switch (ev.key) {
          case 'ArrowDown':
            ev.preventDefault();
            ev.stopPropagation();
            setActiveIndex(indices[curPos < 0 ? 0 : (curPos + 1) % indices.length]);
            return;
          case 'ArrowUp':
            ev.preventDefault();
            ev.stopPropagation();
            setActiveIndex(
              indices[curPos < 0 ? indices.length - 1 : (curPos - 1 + indices.length) % indices.length],
            );
            return;
          case 'Home':
            ev.preventDefault();
            ev.stopPropagation();
            setActiveIndex(indices[0]);
            return;
          case 'End':
            ev.preventDefault();
            ev.stopPropagation();
            setActiveIndex(indices[indices.length - 1]);
            return;
          case 'Enter':
          case ' ': {
            const idx = activeIndex();
            if (idx >= 0) {
              const entry = state.items[idx];
              if (entry && entry.type !== 'separator' && entry.type !== 'heading' && !entry.disabled) {
                ev.preventDefault();
                ev.stopPropagation();
                activate(entry);
              }
            }
            return;
          }
          case 'Tab':
            menu.close();
            return;
        }
      };

      document.addEventListener('pointerdown', onPointerDown, true);
      document.addEventListener('keydown', onKeyDown, true);
      document.addEventListener('scroll', onScroll, true);
      win?.addEventListener('blur', onWindowDismiss);
      win?.addEventListener('resize', onWindowDismiss);

      return () => {
        if (raf !== null && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(raf);
        document.removeEventListener('pointerdown', onPointerDown, true);
        document.removeEventListener('keydown', onKeyDown, true);
        document.removeEventListener('scroll', onScroll, true);
        win?.removeEventListener('blur', onWindowDismiss);
        win?.removeEventListener('resize', onWindowDismiss);
      };
    },
  );

  return (
    <Show when={views().length > 0}>
      <Portal>
        <For each={views()}>
          {(state) => (
            <div
              ref={(el) => {
                panelEl = el;
              }}
              role="menu"
              aria-orientation="vertical"
              aria-label="Context menu"
              class={[
                'sy-menu sy-context-menu fixed z-[950] min-w-[196px] max-w-[280px] outline-none select-none',
                {
                  'sy-menu-up': opensUp(),
                  'sy-menu-leaving': leaving(),
                },
              ]}
              style={{
                left: `${pos().x}px`,
                top: `${pos().y}px`,
                'transform-origin': origin(),
              }}
              onMouseDown={(ev) => ev.preventDefault()}
              onContextMenu={(ev) => {
                ev.preventDefault();
                ev.stopPropagation();
              }}
            >
              <For each={state.items}>
                {(entry, idx) => (
                  <Switch>
                    <Match when={entry.type === 'separator'}>
                      <div role="separator" class="sy-menu-sep" />
                    </Match>
                    <Match when={entry.type === 'heading' ? entry : undefined}>
                      {(heading) => <div class="sy-menu-heading">{heading().label}</div>}
                    </Match>
                    <Match when={entry.type !== 'separator' && entry.type !== 'heading' ? entry : undefined}>
                      {(action) => (
                        <button
                          type="button"
                          role="menuitem"
                          class={[
                            'sy-menu-item items-center justify-between gap-3 py-1.5',
                            {
                              'sy-active': activeIndex() === idx(),
                              'sy-btn-danger': !!action().danger && !action().disabled,
                            },
                          ]}
                          aria-disabled={action().disabled ? 'true' : undefined}
                          disabled={action().disabled}
                          onMouseEnter={() => {
                            if (!action().disabled) setActiveIndex(idx());
                          }}
                          onMouseLeave={() => {
                            if (activeIndex() === idx()) setActiveIndex(-1);
                          }}
                          onClick={() => activate(action())}
                        >
                          <span class="flex min-w-0 items-center gap-2">
                            <Show when={action().icon}>
                              {(iconName) => (
                                <Icon name={iconName()} size={13} class="shrink-0 opacity-80" />
                              )}
                            </Show>
                            <span class="sy-menu-label truncate font-normal">{action().label}</span>
                          </span>
                          <Show when={action().shortcut}>
                            {(shortcut) => (
                              <span class="shrink-0 fs-11 font-mono-ide text-[var(--sy-text-muted)]">
                                {shortcut()}
                              </span>
                            )}
                          </Show>
                        </button>
                      )}
                    </Match>
                  </Switch>
                )}
              </For>
            </div>
          )}
        </For>
      </Portal>
    </Show>
  );
}

export default ContextMenuHost;
