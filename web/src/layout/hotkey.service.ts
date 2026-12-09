/** macOS or iOS, where shortcuts use ⌘ (Meta) where other systems use Ctrl. */
export function isApplePlatform(
  nav: Pick<Navigator, 'platform' | 'userAgent'> | undefined = globalThis.navigator,
): boolean {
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

/** Whether the key event was typed into a terminal (xterm's input lives inside `.xterm`). */
function inTerminal(ev: KeyboardEvent): boolean {
  const target = ev.target as { closest?: (sel: string) => unknown } | null;
  return typeof target?.closest === 'function' && !!target.closest('.xterm');
}

/**
 * Maps a keydown to a shell shortcut, or null.
 *
 * The primary modifier is ⌘ (Meta) on Apple platforms and Ctrl on Windows/Linux:
 * primary+K and primary+Shift+P open the palette, primary+1-9 switch tabs and
 * primary+W closes the tab. Off Apple platforms Ctrl+K (kill-line) and Ctrl+W
 * (delete-word) typed into a terminal belong to the shell, not the app.
 */
export function resolveHotkey(ev: KeyboardEvent, apple: boolean = isApplePlatform()): HotkeyAction | null {
  const key = ev.key.toLowerCase();
  const primary = apple ? ev.metaKey && !ev.ctrlKey : ev.ctrlKey && !ev.metaKey;
  if (primary && !ev.altKey) {
    const shellKey = !apple && !ev.shiftKey && (key === 'k' || key === 'w') && inTerminal(ev);
    if (!shellKey) {
      if (key === 'k' || (ev.shiftKey && key === 'p')) return { kind: 'palette' };
      if (!ev.shiftKey) {
        if (ev.key >= '1' && ev.key <= '9') return { kind: 'select-tab', index: Number(ev.key) - 1 };
        if (key === 'w') return { kind: 'close-tab' };
      }
    }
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
export class HotkeyService {
  private readonly handlers = new Set<HotkeyHandler>();
  private listening = false;

  constructor(private readonly doc: Document | null = typeof document !== 'undefined' ? document : null) {}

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
   * Registers a handler until the returned unregister function is called.
   * Pairs directly with Solid 2.0 `onSettled(() => hotkeys.register(handler))`.
   */
  register(handler: HotkeyHandler): () => void {
    this.handlers.add(handler);
    this.ensureListening();
    return () => {
      this.handlers.delete(handler);
      if (this.handlers.size === 0) this.stopListening();
    };
  }

  dispose(): void {
    this.handlers.clear();
    this.stopListening();
  }

  private ensureListening(): void {
    if (this.listening) return;
    this.doc?.defaultView?.addEventListener('keydown', this.onKeyDown);
    this.listening = true;
  }

  private stopListening(): void {
    if (!this.listening) return;
    this.doc?.defaultView?.removeEventListener('keydown', this.onKeyDown);
    this.listening = false;
  }
}
