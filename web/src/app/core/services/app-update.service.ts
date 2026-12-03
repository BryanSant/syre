import { DestroyRef, Injectable, inject, signal } from '@angular/core';
import { SwUpdate, VersionReadyEvent } from '@angular/service-worker';
import { HostService } from './host.service';
import { RECONNECTED_EVENT } from './syre-socket.service';

/** How often to ask the service worker to look for a new build. */
const CHECK_INTERVAL_MS = 30 * 60 * 1000;

/**
 * Watches the service worker for a newer UI build (e.g. after the hub binary was
 * upgraded) so the app can prompt for a reload instead of running a stale bundle
 * against a newer API.
 */
@Injectable({ providedIn: 'root' })
export class AppUpdateService {
  // Optional: absent in unit tests and when the service worker is not provided.
  private readonly swUpdate = inject(SwUpdate, { optional: true });
  private readonly host = inject(HostService, { optional: true });
  /** The hub this page loaded from (desktop app only). */
  private loaded: HubIdentity | null = null;

  /** True once a new version has been downloaded and is ready to activate. */
  readonly updateReady = signal(false);
  /** True when the cached app is broken and must be reloaded. */
  readonly unrecoverable = signal(false);

  private started = false;

  start(destroyRef: DestroyRef): void {
    if (!this.started && this.host?.isDesktopApp) {
      this.started = true;
      void purgeDesktopWebCaches();
      this.watchHubVersion(destroyRef);
      return;
    }
    const sw = this.swUpdate;
    if (this.started || !sw?.isEnabled) return;
    this.started = true;
    const sub = sw.versionUpdates.subscribe((ev) => {
      if (ev.type === 'VERSION_READY') {
        this.onVersionReady(ev);
      }
    });
    const unrecSub = sw.unrecoverable.subscribe(() => this.unrecoverable.set(true));
    const timer = setInterval(() => void this.check(), CHECK_INTERVAL_MS);
    const onVisible = () => {
      if (document.visibilityState === 'visible') void this.check();
    };
    document.addEventListener('visibilitychange', onVisible);
    destroyRef.onDestroy(() => {
      sub.unsubscribe();
      unrecSub.unsubscribe();
      clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisible);
    });
    void this.check();
  }

  private onVersionReady(_ev: VersionReadyEvent): void {
    this.updateReady.set(true);
  }

  private async check(): Promise<void> {
    try {
      await this.swUpdate?.checkForUpdate();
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
  private watchHubVersion(destroyRef: DestroyRef): void {
    const look = async () => {
      const h = await hubIdentity();
      if (!h) return;
      if (!this.loaded) {
        this.loaded = h;
        return;
      }
      if (h.instance !== this.loaded.instance || h.version !== this.loaded.version) this.reloadNow();
    };
    const timer = setInterval(() => void look(), CHECK_INTERVAL_MS);
    const onVisible = () => {
      if (document.visibilityState === 'visible') void look();
    };
    const onReconnect = () => void look();
    document.addEventListener('visibilitychange', onVisible);
    window.addEventListener(RECONNECTED_EVENT, onReconnect);
    destroyRef.onDestroy(() => {
      clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisible);
      window.removeEventListener(RECONNECTED_EVENT, onReconnect);
    });
    void look();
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
      this.updateReady.set(true); // the prompt instead
      return;
    }
    this.reloadPage();
  }

  /** Reloads the page, bypassing WebView caches in desktop mode (tests replace it). */
  reloadPage: () => void = () => {
    void purgeDesktopWebCaches().finally(() => {
      if (this.host?.isDesktopApp && this.host.hardReload?.()) return;
      document.location.reload();
    });
  };

  /** Activates the downloaded version and reloads into it. */
  async reload(): Promise<void> {
    try {
      if (this.updateReady() && this.swUpdate?.isEnabled) await this.swUpdate.activateUpdate();
    } finally {
      this.reloadPage();
    }
  }

  dismiss(): void {
    this.updateReady.set(false);
  }
}

interface HubIdentity {
  version: string;
  instance: string;
}

/** When the desktop app last reloaded itself (sessionStorage). */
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

/**
 * Unregisters any stray service workers and clears CacheStorage entries in desktop app
 * mode so legacy installs can never serve stale cached assets.
 */
async function purgeDesktopWebCaches(): Promise<void> {
  try {
    if (typeof navigator !== 'undefined' && navigator.serviceWorker?.getRegistrations) {
      const regs = await navigator.serviceWorker.getRegistrations();
      await Promise.all(regs.map((r) => r.unregister().catch(() => false)));
    }
  } catch {
    // Ignore restricted/unsupported serviceWorker contexts.
  }
  try {
    if (typeof caches !== 'undefined' && caches.keys) {
      const keys = await caches.keys();
      await Promise.all(keys.map((k) => caches.delete(k).catch(() => false)));
    }
  } catch {
    // Ignore restricted/unsupported CacheStorage contexts.
  }
}
