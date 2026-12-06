import { createSignal, type Accessor, type Setter } from 'solid-js';

/**
 * The Syre desktop app (SYR-MAZXQ) shows this page in the OS's web view (WKWebView,
 * WebView2, WebKitGTK) and, before any page script runs, defines window.__syreHost.
 * This service is the one place that branches on it: the desktop app registers no
 * service worker, never offers to install the PWA, and shows notifications through
 * the app. A browser (the PWA, a tab, a phone) has no __syreHost and works as before.
 * docs/design/desktop-app.md is the contract with the app.
 */
export interface SyreHostInfo {
  platform: 'macos' | 'windows' | 'linux';
  bridge: 'webkit' | 'webview2';
  version: string;
  /** The page draws the window's title bar (macOS, Windows, and Linux GTK 4). */
  titleBar?: { style: 'overlay'; insetLeft?: number; insetRight?: number; controls?: 'windows' };
  /**
   * True when the native shell filters browser context menus on editable fields down to
   * spelling fixes only and emits `contextMenuFallback` when no spelling items exist.
   */
  spellCheckMenu?: boolean;
}

/**
 * The window's title bar, when the page draws it: the element marked
 * data-sy-titlebar is the bar, and insetLeft/insetRight CSS pixels at its
 * edges are the window's own buttons (0 in full screen, where the OS shows
 * its own bar).
 */
export interface TitleBarState {
  insetLeft: number;
  insetRight: number;
  fullScreen: boolean;
}

function clampInset(v: unknown): number {
  return typeof v === 'number' && Number.isFinite(v) && v >= 0 ? Math.min(v, 400) : 0;
}

/** Pressing these inside the title bar uses them; anything else moves the window. */
const TITLEBAR_INTERACTIVE =
  'a, button, input, select, textarea, label, summary, [role="button"], [role="link"], [role="tab"], [contenteditable], [data-sy-no-drag]';

/** Without a data-sy-titlebar bar (sign-in pages), the top this many pixels drag. */
const BARE_TITLEBAR_PX = 28;

/** A notification the app shows natively. url is a path in the app. */
export interface HostNotification {
  title: string;
  body: string;
  tag?: string;
  url?: string;
}

export type HostPermission = NotificationPermission;

export interface HostWindow {
  __syreHost?: SyreHostInfo;
  location?: { origin: string };
  open?: (url?: string | URL, target?: string, features?: string) => unknown;
  webkit?: { messageHandlers?: { syre?: { postMessage(msg: string): void } } };
  chrome?: { webview?: { postMessage(msg: string): void } };
  document?: { querySelector(selector: string): unknown };
  addEventListener(type: string, listener: (ev: Event) => void): void;
  removeEventListener?: (type: string, listener: (ev: Event) => void) => void;
}

/** The desktop app's info, or null in a browser. */
export function hostInfo(
  w: HostWindow | null = typeof window === 'undefined' ? null : (window as unknown as HostWindow),
): SyreHostInfo | null {
  const h = w?.__syreHost;
  if (!h || typeof h !== 'object') return null;
  if (h.bridge !== 'webkit' && h.bridge !== 'webview2') return null;
  return h;
}

/** A path in the app: "/work/t-1", never "//host" or a URL. */
export function isAppPath(p: unknown): p is string {
  return typeof p === 'string' && p.startsWith('/') && !p.startsWith('//') && !/[\\\r\n]/.test(p);
}

/** How long to wait for the app to answer a permission question. */
const ANSWER_TIMEOUT_MS = 30_000;

export class HostService {
  private readonly win: HostWindow | null;

  /** The desktop app's info; null in a browser. */
  readonly info: SyreHostInfo | null;
  /** This page is the desktop app's window. */
  readonly isDesktopApp: boolean;

  /** The title bar the page draws; null when the window has the OS's own. */
  readonly titleBar: Accessor<TitleBarState | null>;
  private readonly setTitleBar: Setter<TitleBarState | null>;
  private readonly hasOverlayTitleBar: boolean;

  /** True when the page renders Windows caption buttons (minimize, maximize, close). */
  readonly windowControls: boolean;

  /** True when the desktop window is currently maximized (Windows). */
  readonly maximized: Accessor<boolean>;
  private readonly setMaximized: Setter<boolean>;

  private nextId = 1;
  private readonly pending = new Map<number, (state: HostPermission) => void>();
  private readonly fileDropListeners = new Set<(paths: string[]) => void>();
  private readonly contextMenuFallbackListeners = new Set<() => void>();
  private recentFileDrop: { paths: string[]; at: number } | null = null;
  private readonly onHostEventListener: (ev: Event) => void;
  private readonly onTitleBarMouseDown: (ev: Event) => void;

  constructor(
    private readonly navigate: (path: string) => void = () => {},
    win: HostWindow | null = typeof window === 'undefined' ? null : (window as unknown as HostWindow),
  ) {
    this.win = win;
    this.info = hostInfo(this.win);
    this.isDesktopApp = this.info !== null;
    this.hasOverlayTitleBar = this.info?.titleBar?.style === 'overlay';
    this.windowControls = this.info?.titleBar?.controls === 'windows';

    const initialTitleBar: TitleBarState | null =
      this.info?.titleBar?.style === 'overlay'
        ? {
            insetLeft: clampInset(this.info.titleBar.insetLeft),
            insetRight: clampInset(this.info.titleBar.insetRight),
            fullScreen: false,
          }
        : null;

    const [titleBar, setTitleBar] = createSignal<TitleBarState | null>(initialTitleBar);
    const [maximized, setMaximized] = createSignal(false);
    this.titleBar = titleBar;
    this.setTitleBar = setTitleBar;
    this.maximized = maximized;
    this.setMaximized = setMaximized;

    this.onHostEventListener = (ev: Event) => this.onEvent((ev as CustomEvent).detail);
    this.onTitleBarMouseDown = (ev: Event) => this.onTitleBarPress(ev as MouseEvent);

    if (!this.isDesktopApp || !this.win) return;
    this.win.addEventListener('syrehost', this.onHostEventListener);
    this.win.open = (url?: string | URL) => this.open(url);
    if (this.hasOverlayTitleBar) {
      this.win.addEventListener('mousedown', this.onTitleBarMouseDown);
    }
  }

  dispose(): void {
    if (!this.isDesktopApp || !this.win) return;
    this.win.removeEventListener?.('syrehost', this.onHostEventListener);
    if (this.hasOverlayTitleBar) {
      this.win.removeEventListener?.('mousedown', this.onTitleBarMouseDown);
    }
    this.fileDropListeners.clear();
    this.contextMenuFallbackListeners.clear();
    this.pending.clear();
  }

  /**
   * Tells the app the title bar's height whenever it changes (it follows the font
   * size), so the window's buttons stay centered in it. Returns the stop function.
   */
  observeTitleBar(el: HTMLElement): () => void {
    if (!this.hasOverlayTitleBar || typeof ResizeObserver === 'undefined') return () => undefined;
    let sent = 0;
    const send = () => {
      const h = Math.round(el.getBoundingClientRect().height);
      if (h > 0 && h !== sent) {
        sent = h;
        this.post({ type: 'titleBarHeight', height: h });
      }
    };
    const ro = new ResizeObserver(send);
    ro.observe(el);
    send();
    return () => ro.disconnect();
  }

  /**
   * Reports the Windows maximize button's viewport rect (CSS px) so the Win32 host
   * can return HTMAXBUTTON from WM_NCHITTEST for Windows 11 Snap Layouts.
   */
  observeMaxButton(btn: HTMLElement, header: HTMLElement): () => void {
    if (!this.windowControls) return () => undefined;
    let prev = '';
    const send = () => {
      const r = btn.getBoundingClientRect();
      const x = Math.round(r.left);
      const y = Math.round(r.top);
      const width = Math.round(r.width);
      const height = Math.round(r.height);
      const key = `${x},${y},${width},${height}`;
      if (width > 0 && height > 0 && key !== prev) {
        prev = key;
        this.post({ type: 'maxButtonRect', x, y, width, height });
      }
    };
    const ro = typeof ResizeObserver !== 'undefined' ? new ResizeObserver(send) : null;
    ro?.observe(btn);
    ro?.observe(header);
    const onResize = () => send();
    this.win?.addEventListener('resize', onResize);
    send();
    return () => {
      ro?.disconnect();
      this.win?.removeEventListener?.('resize', onResize);
    };
  }

  minimizeWindow(): void {
    this.post({ type: 'windowMinimize' });
  }

  maximizeWindow(): void {
    this.post({ type: 'windowMaximize' });
  }

  closeWindow(): void {
    this.post({ type: 'windowClose' });
  }

  /**
   * A press in the title bar's empty space moves the window; a double click zooms or
   * minimizes it (the app follows the OS setting). The app reads the press from the
   * OS, so this only says where it landed.
   */
  private onTitleBarPress(ev: MouseEvent): void {
    if (ev.button !== 0 || ev.defaultPrevented) return;
    const t = ev.target as Element | null;
    if (!t?.closest) return;
    const bar = t.closest('[data-sy-titlebar]');
    if (!bar && (ev.clientY >= BARE_TITLEBAR_PX || this.win?.document?.querySelector('[data-sy-titlebar]'))) return;
    if (t.closest(TITLEBAR_INTERACTIVE)) return;
    ev.preventDefault(); // no text selection
    this.post({ type: ev.detail === 2 ? 'windowDoubleClick' : 'windowDrag' });
  }

  /**
   * window.open in the app: the hub's own pages open in this window, others in the
   * default browser. A blank window.open() (xterm's link handler opens one, then sets
   * its location) gets a stand-in whose location.href does the same, since the app
   * has no second window.
   */
  open(url?: string | URL): unknown {
    const raw = url === undefined ? '' : String(url);
    if (raw && raw !== 'about:blank') {
      this.openLink(raw);
      return null;
    }
    const go = (u: string) => this.openLink(u);
    return {
      opener: null,
      closed: false,
      close: () => undefined,
      focus: () => undefined,
      location: {
        set href(u: string) {
          go(u);
        },
        assign: go,
        replace: go,
      },
    };
  }

  /** Opens url: in this window when it is the hub's, else outside the app. */
  openLink(url: string): void {
    let u: URL;
    try {
      u = new URL(url, this.win?.location?.origin);
    } catch {
      return;
    }
    if (this.win?.location && u.origin === this.win.location.origin) {
      this.navigate(u.pathname + u.search + u.hash);
      return;
    }
    if (u.protocol === 'http:' || u.protocol === 'https:' || u.protocol === 'mailto:') {
      this.openExternal(u.href);
    }
  }

  /** Shows a native notification; a click opens url in this window. */
  notify(n: HostNotification): void {
    this.post({
      type: 'notify',
      title: n.title,
      body: n.body,
      tag: n.tag ?? '',
      url: isAppPath(n.url) ? n.url : '/',
    });
  }

  /** The app's notification permission. */
  permission(): Promise<HostPermission> {
    return this.ask('permission');
  }

  /** Asks the OS for notification permission (macOS prompts once; others grant). */
  requestPermission(): Promise<HostPermission> {
    return this.ask('requestPermission');
  }

  /** Opens an http(s) or mailto URL in the default browser. */
  openExternal(url: string): void {
    this.post({ type: 'openExternal', url });
  }

  /** Triggers a native paste into the focused element (macOS WKWebView, avoids WebKit's Paste pill). */
  paste(): void {
    this.post({ type: 'paste' });
  }

  /** Asks the native desktop WebView to purge its HTTP/disk cache and reload from the hub origin. */
  hardReload(): boolean {
    return this.post({ type: 'hardReload' });
  }

  /** Subscribes to native OS local file/folder drops forwarded by the desktop app (SYR-7Z8RR). */
  onFileDrop(listener: (paths: string[]) => void): () => void {
    this.fileDropListeners.add(listener);
    return () => this.fileDropListeners.delete(listener);
  }

  /**
   * Subscribes to native `contextMenuFallback` notifications sent when the desktop
   * webview suppressed its context menu (no spelling fixes to show) and wants Syre
   * to render its own HTML edit menu instead.
   */
  onContextMenuFallback(listener: () => void): () => void {
    this.contextMenuFallbackListeners.add(listener);
    return () => this.contextMenuFallbackListeners.delete(listener);
  }

  /**
   * Returns and clears local filesystem paths from a native fileDrop event that arrived
   * within the last maxAgeMs (used by DOM drop handlers to correlate native drop paths).
   */
  consumeRecentFileDrop(maxAgeMs = 1000): string[] | null {
    const cur = this.recentFileDrop;
    this.recentFileDrop = null;
    if (!cur || Date.now() - cur.at > maxAgeMs || cur.paths.length === 0) return null;
    return cur.paths;
  }

  private ask(type: 'permission' | 'requestPermission'): Promise<HostPermission> {
    if (!this.isDesktopApp) return Promise.resolve('denied');
    const id = this.nextId++;
    return new Promise<HostPermission>((resolve) => {
      const timer = setTimeout(() => {
        this.pending.delete(id);
        resolve('default');
      }, ANSWER_TIMEOUT_MS);
      this.pending.set(id, (state) => {
        clearTimeout(timer);
        resolve(state);
      });
      if (!this.post({ type, id })) {
        clearTimeout(timer);
        this.pending.delete(id);
        resolve('denied');
      }
    });
  }

  private post(msg: Record<string, unknown>): boolean {
    if (!this.info || !this.win) return false;
    const json = JSON.stringify(msg);
    try {
      if (this.info.bridge === 'webkit') {
        const h = this.win.webkit?.messageHandlers?.syre;
        if (!h) return false;
        h.postMessage(json);
      } else {
        const v = this.win.chrome?.webview;
        if (!v) return false;
        v.postMessage(json);
      }
      return true;
    } catch {
      return false;
    }
  }

  private onEvent(detail: unknown): void {
    if (!detail || typeof detail !== 'object') return;
    const d = detail as { type?: string; id?: number; state?: string; url?: unknown };
    switch (d.type) {
      case 'permission': {
        const done = typeof d.id === 'number' ? this.pending.get(d.id) : undefined;
        if (!done) return;
        this.pending.delete(d.id!);
        done(d.state === 'granted' || d.state === 'denied' ? d.state : 'default');
        return;
      }
      case 'open':
        if (isAppPath(d.url)) this.navigate(d.url);
        return;
      case 'window': {
        if (!this.hasOverlayTitleBar) return;
        const w = detail as { insetLeft?: unknown; insetRight?: unknown; fullScreen?: unknown; maximized?: unknown };
        this.setTitleBar({
          insetLeft: clampInset(w.insetLeft),
          insetRight: clampInset(w.insetRight),
          fullScreen: w.fullScreen === true,
        });
        if (typeof w.maximized === 'boolean') this.setMaximized(w.maximized);
        return;
      }
      case 'fileDrop': {
        const raw = (detail as { paths?: unknown }).paths;
        if (!Array.isArray(raw)) return;
        const paths = raw.filter((p): p is string => typeof p === 'string' && p.trim().length > 0).map((p) => p.trim());
        if (paths.length === 0) return;
        this.recentFileDrop = { paths, at: Date.now() };
        for (const fn of this.fileDropListeners) fn(paths);
        return;
      }
      case 'contextMenuFallback': {
        for (const fn of this.contextMenuFallbackListeners) fn();
        return;
      }
    }
  }
}
