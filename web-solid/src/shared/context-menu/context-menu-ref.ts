import { createEffect, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { ContextMenuEntry, ContextMenuProvider } from './context-menu.models';
import type { ContextMenuService } from './context-menu.service';

export type ContextMenuSource = readonly ContextMenuEntry[] | ContextMenuProvider;

/**
 * Imperatively attaches a `contextmenu` listener to `el` that resolves `source`
 * and opens Syre's custom context menu via `menu.open(...)`. Returns a cleanup function.
 */
export function attachContextMenu(
  el: HTMLElement,
  menu: ContextMenuService,
  source: ContextMenuSource | (() => ContextMenuSource),
  label = 'Context menu',
  isMacDesktop = false,
): () => void {
  const onContextMenu = (ev: MouseEvent) => {
    if (ev.defaultPrevented) return;
    if (isMacDesktop && ev.altKey) {
      menu.close();
      return;
    }
    const resolved =
      typeof source === 'function'
        ? (source as (ev: MouseEvent) => ContextMenuEntry[] | ContextMenuSource | null | undefined)(ev)
        : source;
    const items =
      typeof resolved === 'function' ? resolved(ev) : resolved ? [...resolved] : null;
    if (!items || items.length === 0) return;
    ev.preventDefault();
    menu.open(ev.clientX, ev.clientY, items, label);
  };

  el.addEventListener('contextmenu', onContextMenu);
  return () => el.removeEventListener('contextmenu', onContextMenu);
}

/**
 * Solid 2.0 ref helper that attaches a custom Syre context menu to any element.
 * Handles conditional mount/unmount cleanly via reactive element tracking.
 *
 * Usage:
 * ```tsx
 * const menuRef = useContextMenu(() => [...entries]);
 * <div ref={menuRef}>...</div>
 * ```
 */
export function useContextMenu(
  source: ContextMenuSource,
  label = 'Context menu',
): (el: HTMLElement | undefined) => void {
  const app = useApp();
  const [target, setTarget] = createSignal<HTMLElement | undefined>(undefined);

  createEffect(
    () => target(),
    (el) => {
      if (!el) return;
      const isMacDesktop = app.host.info?.platform === 'macos';
      return attachContextMenu(el, app.contextMenu, source, label, isMacDesktop);
    },
  );

  return (el) => {
    setTarget(el);
  };
}
