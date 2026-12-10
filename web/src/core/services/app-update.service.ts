import { createSignal, type Accessor, type Setter } from 'solid-js';
import { registerSW, type RegisterSWOptions } from 'virtual:pwa-register';
import type { HostService } from './host.service';

/** How often to ask the service worker (or hub health) to look for a new build. */
const CHECK_INTERVAL_MS = 30 * 60 * 1000;

/** How often a failed chunk's reload asks whether the hub answers again. */
const HUB_RETRY_MS = 1000;

/** Dispatched on window when the socket opens again after it was connected. */
export const RECONNECTED_EVENT = 'syre:reconnected';

export type RegisterSWFn = (options?: RegisterSWOptions) => (reloadPage?: boolean) => Promise<void>;

/**
 * Watches the service worker for a newer UI build (e.g. after the hub binary was
 * upgraded) so the app can prompt for a reload instead of running a stale bundle
 * against a newer API.
 */
export class AppUpdateService {
  /** The hub this page loaded from (desktop app only). */
  private loaded: HubIdentity | null = null;
  private registration: ServiceWorkerRegistration | null = null;

  /** The hub version this page loaded from ('' when it is not known). */
  loadedVersion(): string {
    return this.loaded?.version ?? '';
  }

  private updateSW: ((reloadPage?: boolean) => Promise<void>) | null = null;

  /** True once a new version has been downloaded and is ready to activate. */
  readonly updateReady: Accessor<boolean>;
  private readonly setUpdateReady: Setter<boolean>;

  /** True when the cached app is broken and must be reloaded. */
  readonly unrecoverable: Accessor<boolean>;
  private readonly setUnrecoverable: Setter<boolean>;

  private started = false;

  /** A failed chunk's reload is waiting for the hub to answer (chunkFailed). */
  private awaitingHub = false;

  constructor(
    private readonly host: HostService,
    private readonly registerSwFn?: RegisterSWFn,
  ) {
    const [updateReady, setUpdateReady] = createSignal(false);
    const [unrecoverable, setUnrecoverable] = createSignal(false);
    this.updateReady = updateReady;
    this.setUpdateReady = setUpdateReady;
    this.unrecoverable = unrecoverable;
    this.setUnrecoverable = setUnrecoverable;
  }

  /**
   * Starts watching for app updates (desktop WebView `/api/health` watcher or browser
   * PWA `virtual:pwa-register` watcher). Returns a disposer cleanup function.
   */
  start(): () => void {
    if (this.started) return () => undefined;
    if (this.host.isDesktopApp) {
      this.started = true;
      return this.watchHubVersion();
    }

    const customRegister = this.registerSwFn;
    if (
      !customRegister &&
      (import.meta.env.DEV || typeof navigator === 'undefined' || !('serviceWorker' in navigator))
    ) {
      return () => undefined;
    }

    this.started = true;
    let disposed = false;

    const registerOptions: RegisterSWOptions = {
      immediate: false,
      onNeedRefresh: () => {
        if (!disposed) this.setUpdateReady(true);
      },
      onRegisteredSW: (_swScriptUrl, reg) => {
        if (!disposed) this.registration = reg ?? null;
      },
      onRegisterError: () => {
        // Offline or SW not ready: try again next interval.
      },
    };

    if (customRegister) {
      this.updateSW = customRegister(registerOptions);
    } else {
      this.updateSW = registerSW(registerOptions);
    }

    const timer = setInterval(() => void this.check(), CHECK_INTERVAL_MS);
    const onVisible = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
        void this.check();
      }
    };
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', onVisible);
    }
    void this.check();

    return () => {
      disposed = true;
      clearInterval(timer);
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', onVisible);
      }
      this.started = false;
    };
  }

  private async check(): Promise<void> {
    try {
      const reg =
        this.registration ??
        (typeof navigator !== 'undefined' && 'serviceWorker' in navigator
          ? ((await navigator.serviceWorker.getRegistration()) ?? null)
          : null);
      if (reg) {
        this.registration = reg;
        await reg.update();
      }
    } catch {
      // Offline or SW not ready: try again next interval.
    }
  }

  /**
   * The desktop app (SYR-MAZXQ) has no service worker, and its page can stay open for
   * days. When the hub is another instance than the one the page loaded from (restarted
   * or upgraded: `syre setup`, `syre stop` and `syre open`), the page reloads itself,
   * at once: the window is the app, so there's nobody to ask. It checks when the socket
   * reconnects, when the window shows, and every 30 minutes. Composer drafts survive
   * the reload (sessionStorage).
   */
  private watchHubVersion(): () => void {
    const look = async () => {
      const h = await hubIdentity();
      if (!h) return;
      if (!this.loaded) {
        this.loaded = h;
        return;
      }
      if (h.instance !== this.loaded.instance || h.version !== this.loaded.version) {
        this.reloadNow();
      }
    };
    const timer = setInterval(() => void look(), CHECK_INTERVAL_MS);
    const onVisible = () => {
      if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
        void look();
      }
    };
    const onReconnect = () => void look();
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', onVisible);
    }
    if (typeof window !== 'undefined') {
      window.addEventListener(RECONNECTED_EVENT, onReconnect);
    }
    void look();

    return () => {
      clearInterval(timer);
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', onVisible);
      }
      if (typeof window !== 'undefined') {
        window.removeEventListener(RECONNECTED_EVENT, onReconnect);
      }
      this.started = false;
    };
  }

  /** Reloads the page, at most once a minute (a hub that keeps restarting can't loop it). */
  private reloadNow(): void {
    const now = Date.now();
    let last = 0;
    try {
      last = Number(sessionStorage.getItem(RELOADED_AT_KEY) || 0);
      sessionStorage.setItem(RELOADED_AT_KEY, String(now));
    } catch {
      // no storage: reload anyway
    }
    if (now - last < 60_000) {
      this.setUpdateReady(true); // the prompt instead
      return;
    }
    this.reloadPage();
  }

  /** Reloads the page, bypassing WebView caches in desktop mode (tests replace it). */
  reloadPage: () => void = () => {
    if (this.host.isDesktopApp && this.host.hardReload()) return;
    document.location.reload();
  };

  /** Activates the downloaded version and reloads into it. */
  async reload(): Promise<void> {
    if (this.updateReady() && this.updateSW) {
      try {
        await this.updateSW(true);
        return;
      } catch {
        // Fall through to hard reload below.
      }
    }
    this.reloadPage();
  }

  markUnrecoverable(): void {
    this.setUnrecoverable(true);
  }

  /**
   * A lazy part of this build could not be loaded: the hub was upgraded under the page
   * (its old chunks are gone), or it is down for a moment (restarting) and the chunk is
   * not gone at all. The page reloads into the hub's build as soon as the hub answers:
   * reloading while it is down would put the browser's error page where the app was (at
   * most once a minute; else the "can no longer run" prompt stays up).
   */
  chunkFailed(): void {
    this.markUnrecoverable();
    if (this.awaitingHub) return;
    this.awaitingHub = true;
    void (async () => {
      while (!(await hubIdentity())) await new Promise((r) => setTimeout(r, HUB_RETRY_MS));
      this.awaitingHub = false;
      this.reloadNow();
    })();
  }

  /**
   * Turns failed dynamic imports into chunkFailed: Vite's preload errors and any
   * unhandled rejection that is a failed import. Returns the disposer.
   */
  watchChunkErrors(): () => void {
    if (typeof window === 'undefined') return () => undefined;
    const onPreload = (ev: Event) => {
      ev.preventDefault();
      this.chunkFailed();
    };
    const onRejection = (ev: PromiseRejectionEvent) => {
      if (isChunkLoadError(ev.reason)) {
        ev.preventDefault();
        this.chunkFailed();
      }
    };
    window.addEventListener('vite:preloadError', onPreload);
    window.addEventListener('unhandledrejection', onRejection);
    return () => {
      window.removeEventListener('vite:preloadError', onPreload);
      window.removeEventListener('unhandledrejection', onRejection);
    };
  }

  dismiss(): void {
    this.setUpdateReady(false);
  }
}

interface HubIdentity {
  version: string;
  instance: string;
}

/**
 * Whether err is a failed dynamic import (a lazy chunk the hub no longer has): the
 * messages Chromium, Firefox and WebKit give, and Vite's preload error.
 */
export function isChunkLoadError(err: unknown): boolean {
  const msg = err instanceof Error ? `${err.name} ${err.message}` : String(err ?? '');
  return /Failed to fetch dynamically imported module|error loading dynamically imported module|Importing a module script failed|Unable to preload CSS|Failed to load module script/i.test(
    msg,
  );
}

/** When the page last reloaded itself (sessionStorage). */
const RELOADED_AT_KEY = 'syre.reloadedAt';

/** The hub's version and instance from /api/health (null when it can't be read). */
async function hubIdentity(): Promise<HubIdentity | null> {
  try {
    const res = await fetch('/api/health', { cache: 'no-store' });
    if (!res.ok) return null;
    const body = (await res.json()) as { version?: string; instance?: string };
    return { version: body.version ?? '', instance: body.instance ?? '' };
  } catch {
    return null;
  }
}
