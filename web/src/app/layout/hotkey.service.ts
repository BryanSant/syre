import { DOCUMENT } from '@angular/common';
import { DestroyRef, Injectable, inject } from '@angular/core';

/** macOS or iOS, where shortcuts use ⌘ (Meta) where other systems use Ctrl. */
export function isApplePlatform(nav: Pick<Navigator, 'platform' | 'userAgent'> | undefined = globalThis.navigator): boolean {
  if (!nav) return false;
  const uaData = (nav as { userAgentData?: { platform?: string } }).userAgentData;
  return /mac|iphone|ipad|ipod/i.test(uaData?.platform || nav.platform || nav.userAgent || '');
}

/**
 * A primary-modifier shortcut as the platform writes it: `alt` adds Option/Alt.
 * ⌘B and ⌥⌘B on Apple systems, Ctrl+B and Ctrl+Alt+B elsewhere.
 */
export function shortcutLabel(key: string, alt: boolean, apple: boolean): string {
  const k = key.toUpperCase();
  if (apple) return `${alt ? '⌥' : ''}⌘${k}`;
  return `Ctrl+${alt ? 'Alt+' : ''}${k}`;
}

/** The same shortcut in `aria-keyshortcuts` form, e.g. "Meta+Alt+B" or "Control+B". */
export function ariaShortcut(key: string, alt: boolean, apple: boolean): string {
  return `${apple ? 'Meta' : 'Control'}+${alt ? 'Alt+' : ''}${key.toUpperCase()}`;
}

/** Global shortcuts understood by the app shell. */
export type HotkeyAction =
  | { kind: 'palette' }
  | { kind: 'select-tab'; index: number }
  | { kind: 'close-tab' }
  | { kind: 'escape' };

/**
 * Maps a keydown to a shell shortcut, or null.
 *
 * ⌘/Ctrl+K and ⌘/Ctrl+Shift+P open the palette. Tab switching (1-9) and close-tab (W)
 * use ⌘ (Meta) on Apple platforms and Ctrl on Windows/Linux.
 */
export function resolveHotkey(ev: KeyboardEvent, apple: boolean = isApplePlatform()): HotkeyAction | null {
  const key = ev.key.toLowerCase();
  const meta = ev.metaKey || ev.ctrlKey;
  if (meta && !ev.altKey && (key === 'k' || (ev.shiftKey && key === 'p'))) return { kind: 'palette' };
  const primary = apple ? ev.metaKey && !ev.ctrlKey : ev.ctrlKey && !ev.metaKey;
  if (primary && !ev.altKey && !ev.shiftKey) {
    if (ev.key >= '1' && ev.key <= '9') return { kind: 'select-tab', index: Number(ev.key) - 1 };
    if (key === 'w') return { kind: 'close-tab' };
  }
  if (ev.key === 'Escape') return { kind: 'escape' };
  return null;
}

/**
 * Handler for a resolved shortcut. Return true when the shortcut was handled, in
 * which case the browser default is prevented.
 */
export type HotkeyHandler = (action: HotkeyAction, ev: KeyboardEvent) => boolean;

/** Owns the single window keydown listener for global shortcuts. */
@Injectable({ providedIn: 'root' })
export class HotkeyService {
  private readonly document = inject(DOCUMENT);
  private readonly handlers = new Set<HotkeyHandler>();
  private listening = false;

  private readonly onKeyDown = (ev: KeyboardEvent): void => {
    if ((ev.ctrlKey || ev.metaKey) && !ev.shiftKey && !ev.altKey && ev.key.toLowerCase() === 'p') {
      ev.preventDefault();
      return;
    }
    const action = resolveHotkey(ev);
    if (!action) return;
    for (const handler of this.handlers) {
      if (handler(action, ev)) {
        ev.preventDefault();
        return;
      }
    }
  };

  /**
   * Registers a handler for the lifetime of the caller's injection context (or until
   * the returned function is called).
   */
  register(handler: HotkeyHandler, destroyRef: DestroyRef = inject(DestroyRef)): () => void {
    this.handlers.add(handler);
    this.ensureListening();
    const unregister = () => {
      this.handlers.delete(handler);
      if (this.handlers.size === 0) this.stopListening();
    };
    destroyRef.onDestroy(unregister);
    return unregister;
  }

  private ensureListening(): void {
    if (this.listening) return;
    this.document.defaultView?.addEventListener('keydown', this.onKeyDown);
    this.listening = true;
  }

  private stopListening(): void {
    if (!this.listening) return;
    this.document.defaultView?.removeEventListener('keydown', this.onKeyDown);
    this.listening = false;
  }
}
