import { Injectable, computed, inject, signal } from '@angular/core';
import { SwPush } from '@angular/service-worker';
import { PushPrefs } from '../models/syre.models';
import { ApiClientService } from './api-client.service';
import { HostService } from './host.service';

/** Where the desktop app keeps its notification endpoint ("syre-desktop:<id>"). */
const DESKTOP_ENDPOINT_KEY = 'syre.desktopEndpoint';
/** Set while the desktop app's notifications are on (NotificationService reads it). */
export const DESKTOP_NOTIFY_KEY = 'syre.desktopNotify';

/**
 * Web Push on this device (SYR-Z15J6): subscribe through Angular's service worker after
 * the user asks for it, keep the hub's copy of the subscription and prefs in step, and
 * send a test notification. A notification click opens the session (the hub's payload
 * carries the service worker's navigateLastFocusedOrOpen action).
 *
 * In the desktop app (SYR-MAZXQ) there is no service worker or push service: the app
 * subscribes with a "syre-desktop:<id>" endpoint, the hub sends each notification over
 * this page's socket, and the app shows it natively (SyreSocketService passes it on).
 * Prefs, quiet hours and the test button are the same.
 */
@Injectable({ providedIn: 'root' })
export class PushService {
  private readonly api = inject(ApiClientService);
  private readonly sw = inject(SwPush);
  private readonly host = inject(HostService);

  readonly loaded = signal(false);
  readonly subscribed = signal(false);
  readonly prefs = signal<PushPrefs>({});
  readonly busy = signal(false);
  readonly error = signal('');
  readonly testResult = signal('');
  private publicKey = '';

  /** The desktop app delivers notifications itself. */
  readonly desktopApp = this.host.isDesktopApp;
  /** Push works here: a service worker and the Push API (and on iOS, the installed app). */
  readonly supported = computed(
    () =>
      this.desktopApp ||
      (this.sw.isEnabled && typeof window !== 'undefined' && 'PushManager' in window),
  );
  /** iOS only allows push for an app on the Home Screen. */
  readonly needsInstall = computed(() => !this.desktopApp && isIOS() && !isStandalone());
  readonly permission = signal<NotificationPermission | 'unsupported'>(
    this.desktopApp
      ? 'default'
      : typeof Notification === 'undefined'
        ? 'unsupported'
        : Notification.permission,
  );

  async load(): Promise<void> {
    try {
      const cfg = await this.api.getPushConfig();
      this.publicKey = cfg.public_key;
      this.prefs.set(cfg.prefs ?? {});
      const current = await this.currentEndpoint();
      this.subscribed.set(!!current && cfg.endpoints.includes(current));
      if (this.desktopApp) {
        this.permission.set(await this.host.permission());
        setFlag(DESKTOP_NOTIFY_KEY, this.subscribed());
      }
      this.error.set('');
    } catch (e) {
      this.error.set(errText(e));
    } finally {
      this.loaded.set(true);
    }
  }

  /** Turns notifications on for this device: the browser asks for permission here. */
  async enable(): Promise<void> {
    if (!this.supported()) return;
    this.busy.set(true);
    this.error.set('');
    if (this.desktopApp) {
      await this.enableDesktop();
      return;
    }
    try {
      if (!this.publicKey) await this.load();
      const sub = await this.sw.requestSubscription({ serverPublicKey: this.publicKey });
      this.permission.set(Notification.permission);
      await this.api.addPushSubscription(sub.toJSON(), this.prefs());
      this.subscribed.set(true);
    } catch (e) {
      this.permission.set(
        typeof Notification === 'undefined' ? 'unsupported' : Notification.permission,
      );
      this.error.set(
        this.permission() === 'denied'
          ? 'Notifications are blocked for this site in the browser settings.'
          : errText(e),
      );
    } finally {
      this.busy.set(false);
    }
  }

  /** The desktop app: the OS's permission, then a syre-desktop: subscription. */
  private async enableDesktop(): Promise<void> {
    try {
      const state = await this.host.requestPermission();
      this.permission.set(state);
      if (state !== 'granted') {
        this.error.set(
          state === 'denied'
            ? 'Notifications are off for Syre in the system settings.'
            : 'Syre did not get permission to show notifications.',
        );
        return;
      }
      await this.api.addPushSubscription({ endpoint: desktopEndpoint() }, this.prefs());
      this.subscribed.set(true);
      setFlag(DESKTOP_NOTIFY_KEY, true);
    } catch (e) {
      this.error.set(errText(e));
    } finally {
      this.busy.set(false);
    }
  }

  async disable(): Promise<void> {
    this.busy.set(true);
    try {
      const endpoint = await this.currentEndpoint();
      if (endpoint) await this.api.removePushSubscription(endpoint);
      if (this.desktopApp) setFlag(DESKTOP_NOTIFY_KEY, false);
      else await this.sw.unsubscribe().catch(() => undefined);
      this.subscribed.set(false);
    } catch (e) {
      this.error.set(errText(e));
    } finally {
      this.busy.set(false);
    }
  }

  async savePrefs(prefs: PushPrefs): Promise<void> {
    this.prefs.set(prefs);
    try {
      await this.api.setPushPrefs(prefs);
      this.error.set('');
    } catch (e) {
      this.error.set(errText(e));
    }
  }

  async test(): Promise<void> {
    this.testResult.set('');
    try {
      const r = await this.api.sendTestPush();
      this.testResult.set(
        r.sent > 0 ? 'Sent: it should appear in a moment.' : 'The push service did not accept it.',
      );
    } catch (e) {
      this.testResult.set(errText(e));
    }
  }

  private async currentEndpoint(): Promise<string> {
    if (this.desktopApp) return desktopEndpoint();
    if (!this.supported()) return '';
    return new Promise((resolve) => {
      const s = this.sw.subscription.subscribe((sub) => {
        resolve(sub?.endpoint ?? '');
        queueMicrotask(() => s.unsubscribe());
      });
      setTimeout(() => resolve(''), 2000);
    });
  }
}

/** The desktop app's endpoint, made once and kept in its own (non-browser) storage. */
export function desktopEndpoint(): string {
  let id = '';
  try {
    id = localStorage.getItem(DESKTOP_ENDPOINT_KEY) ?? '';
  } catch {
    // storage unavailable: a new id each time is still correct, only less tidy
  }
  if (!/^syre-desktop:[A-Za-z0-9-]{8,64}$/.test(id)) {
    const rand =
      typeof crypto !== 'undefined' && 'randomUUID' in crypto
        ? crypto.randomUUID()
        : Math.random().toString(36).slice(2) + Date.now().toString(36);
    id = `syre-desktop:${rand}`;
    try {
      localStorage.setItem(DESKTOP_ENDPOINT_KEY, id);
    } catch {
      // ignore
    }
  }
  return id;
}

function setFlag(key: string, on: boolean): void {
  try {
    if (on) localStorage.setItem(key, '1');
    else localStorage.removeItem(key);
  } catch {
    // ignore
  }
}

function errText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

export function isIOS(
  ua: string = typeof navigator === 'undefined' ? '' : navigator.userAgent,
): boolean {
  return /iPhone|iPad|iPod/.test(ua);
}

function isStandalone(): boolean {
  if (typeof window === 'undefined') return false;
  return (
    window.matchMedia?.('(display-mode: standalone)').matches ||
    (navigator as Navigator & { standalone?: boolean }).standalone === true
  );
}
