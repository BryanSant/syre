import { createMemo, createSignal, type Accessor, type Setter } from 'solid-js';
import type { PushPrefs } from '../models/syre.models';
import type { ApiClientService } from './api-client.service';
import type { HostService } from './host.service';

/** Where the desktop app keeps its notification endpoint ("syre-desktop:<id>"). */
const DESKTOP_ENDPOINT_KEY = 'syre.desktopEndpoint';
/** Set while the desktop app's notifications are on (NotificationService reads it). */
export const DESKTOP_NOTIFY_KEY = 'syre.desktopNotify';

/**
 * Web Push on this device (SYR-Z15J6): subscribe through the browser's Service Worker
 * PushManager after the user asks for it, keep the hub's copy of the subscription and
 * prefs in step, and send a test notification. A notification click opens the session
 * (handled by `src/sw.ts`).
 *
 * In the desktop app (SYR-MAZXQ) there is no service worker or push service: the app
 * subscribes with a "syre-desktop:<id>" endpoint, the hub sends each notification over
 * this page's socket, and the app shows it natively (SyreSocketService passes it on).
 * Prefs, quiet hours and the test button are the same.
 */
export class PushService {
  readonly loaded: Accessor<boolean>;
  private readonly setLoaded: Setter<boolean>;

  readonly subscribed: Accessor<boolean>;
  private readonly setSubscribed: Setter<boolean>;

  readonly prefs: Accessor<PushPrefs>;
  private readonly setPrefs: Setter<PushPrefs>;
  private currentPrefs: PushPrefs = {};

  readonly busy: Accessor<boolean>;
  private readonly setBusy: Setter<boolean>;

  readonly error: Accessor<string>;
  private readonly setError: Setter<string>;

  readonly testResult: Accessor<string>;
  private readonly setTestResult: Setter<string>;

  private publicKey = '';

  /** The desktop app delivers notifications itself. */
  readonly desktopApp: boolean;

  /** Push works here: a service worker and the Push API (and on iOS, the installed app). */
  readonly supported: Accessor<boolean>;

  /** iOS only allows push for an app on the Home Screen. */
  readonly needsInstall: Accessor<boolean>;

  readonly permission: Accessor<NotificationPermission | 'unsupported'>;
  private readonly setPermission: Setter<NotificationPermission | 'unsupported'>;

  constructor(
    private readonly api: ApiClientService,
    private readonly host: HostService,
  ) {
    this.desktopApp = this.host.isDesktopApp;

    const [loaded, setLoaded] = createSignal(false);
    const [subscribed, setSubscribed] = createSignal(false);
    const [prefs, setPrefs] = createSignal<PushPrefs>({});
    const [busy, setBusy] = createSignal(false);
    const [error, setError] = createSignal('');
    const [testResult, setTestResult] = createSignal('');

    const initialPermission: NotificationPermission | 'unsupported' = this.desktopApp
      ? 'default'
      : typeof Notification === 'undefined'
        ? 'unsupported'
        : Notification.permission;
    const [permission, setPermission] = createSignal<NotificationPermission | 'unsupported'>(initialPermission);

    this.loaded = loaded;
    this.setLoaded = setLoaded;
    this.subscribed = subscribed;
    this.setSubscribed = setSubscribed;
    this.prefs = prefs;
    this.setPrefs = setPrefs;
    this.busy = busy;
    this.setBusy = setBusy;
    this.error = error;
    this.setError = setError;
    this.testResult = testResult;
    this.setTestResult = setTestResult;
    this.permission = permission;
    this.setPermission = setPermission;

    this.supported = createMemo(
      () =>
        this.desktopApp ||
        (typeof window !== 'undefined' &&
          typeof navigator !== 'undefined' &&
          'serviceWorker' in navigator &&
          'PushManager' in window),
    );
    this.needsInstall = createMemo(() => !this.desktopApp && isIOS() && !isStandalone());
  }

  async load(): Promise<void> {
    try {
      const cfg = await this.api.getPushConfig();
      this.publicKey = cfg.public_key;
      const nextPrefs = cfg.prefs ?? {};
      this.currentPrefs = nextPrefs;
      this.setPrefs(nextPrefs);
      const current = await this.currentEndpoint();
      const isSub = !!current && cfg.endpoints.includes(current);
      this.setSubscribed(isSub);
      if (this.desktopApp) {
        this.setPermission(await this.host.permission());
        setFlag(DESKTOP_NOTIFY_KEY, isSub);
      }
      this.setError('');
    } catch (e) {
      this.setError(errText(e));
    } finally {
      this.setLoaded(true);
    }
  }

  /** Turns notifications on for this device: the browser asks for permission here. */
  async enable(): Promise<void> {
    if (!this.supported()) return;
    this.setBusy(true);
    this.setError('');
    if (this.desktopApp) {
      await this.enableDesktop();
      return;
    }
    try {
      if (!this.publicKey) await this.load();
      const reg = await getSwRegistration(5000);
      if (!reg?.pushManager) {
        throw new Error('Service worker is not ready for push notifications.');
      }
      const key = urlBase64ToUint8Array(this.publicKey);
      let existing = await reg.pushManager.getSubscription();
      // A subscription made for another hub key (the hub's ~/.syre was wiped) never gets
      // a push: replace it.
      if (existing && !sameBytes(existing.options.applicationServerKey, key)) {
        await existing.unsubscribe().catch(() => undefined);
        existing = null;
      }
      const sub =
        existing ??
        (await reg.pushManager.subscribe({
          userVisibleOnly: true,
          applicationServerKey: key,
        }));
      this.setPermission(typeof Notification === 'undefined' ? 'unsupported' : Notification.permission);
      await this.api.addPushSubscription(sub.toJSON(), this.currentPrefs);
      this.setSubscribed(true);
    } catch (e) {
      const perm = typeof Notification === 'undefined' ? 'unsupported' : Notification.permission;
      this.setPermission(perm);
      this.setError(
        perm === 'denied'
          ? 'Notifications are blocked for this site in the browser settings.'
          : errText(e),
      );
    } finally {
      this.setBusy(false);
    }
  }

  /** The desktop app: the OS's permission, then a syre-desktop: subscription. */
  private async enableDesktop(): Promise<void> {
    try {
      const state = await this.host.requestPermission();
      this.setPermission(state);
      if (state !== 'granted') {
        this.setError(
          state === 'denied'
            ? 'Notifications are off for Syre in the system settings.'
            : 'Syre did not get permission to show notifications.',
        );
        return;
      }
      await this.api.addPushSubscription({ endpoint: desktopEndpoint() }, this.currentPrefs);
      this.setSubscribed(true);
      setFlag(DESKTOP_NOTIFY_KEY, true);
    } catch (e) {
      this.setError(errText(e));
    } finally {
      this.setBusy(false);
    }
  }

  async disable(): Promise<void> {
    this.setBusy(true);
    try {
      const endpoint = await this.currentEndpoint();
      if (endpoint) await this.api.removePushSubscription(endpoint);
      if (this.desktopApp) {
        setFlag(DESKTOP_NOTIFY_KEY, false);
      } else {
        const reg = await getSwRegistration(2000);
        const sub = await reg?.pushManager?.getSubscription();
        await sub?.unsubscribe().catch(() => undefined);
      }
      this.setSubscribed(false);
    } catch (e) {
      this.setError(errText(e));
    } finally {
      this.setBusy(false);
    }
  }

  async savePrefs(prefs: PushPrefs): Promise<void> {
    this.currentPrefs = prefs;
    this.setPrefs(prefs);
    try {
      await this.api.setPushPrefs(prefs);
      this.setError('');
    } catch (e) {
      this.setError(errText(e));
    }
  }

  async test(): Promise<void> {
    this.setTestResult('');
    try {
      const r = await this.api.sendTestPush();
      this.setTestResult(
        r.sent > 0 ? 'Sent: it should appear in a moment.' : 'The push service did not accept it.',
      );
    } catch (e) {
      this.setTestResult(errText(e));
    }
  }

  private async currentEndpoint(): Promise<string> {
    if (this.desktopApp) return desktopEndpoint();
    if (!this.supported()) return '';
    try {
      const reg = await getSwRegistration(2000);
      const sub = await reg?.pushManager?.getSubscription();
      return sub?.endpoint ?? '';
    } catch {
      return '';
    }
  }
}

/** Converts a URL-safe base64 VAPID public key into a Uint8Array for PushManager.subscribe. */
export function urlBase64ToUint8Array(base64String: string): Uint8Array<ArrayBuffer> {
  const padding = '='.repeat((4 - (base64String.length % 4)) % 4);
  const base64 = (base64String + padding).replace(/-/g, '+').replace(/_/g, '/');
  const rawData = atob(base64);
  const output = new Uint8Array(new ArrayBuffer(rawData.length));
  for (let i = 0; i < rawData.length; i++) {
    output[i] = rawData.charCodeAt(i);
  }
  return output;
}

function sameBytes(a: ArrayBuffer | null | undefined, b: Uint8Array): boolean {
  if (!a || a.byteLength !== b.byteLength) return false;
  const av = new Uint8Array(a);
  return av.every((x, i) => x === b[i]);
}

async function getSwRegistration(timeoutMs: number): Promise<ServiceWorkerRegistration | null> {
  if (typeof navigator === 'undefined' || !('serviceWorker' in navigator)) return null;
  try {
    if (typeof navigator.serviceWorker.getRegistration === 'function') {
      const existing = await navigator.serviceWorker.getRegistration();
      if (existing) return existing;
    }
  } catch {
    // Fall back to navigator.serviceWorker.ready
  }
  return new Promise<ServiceWorkerRegistration | null>((resolve) => {
    let settled = false;
    const timer = setTimeout(() => {
      if (!settled) {
        settled = true;
        resolve(null);
      }
    }, timeoutMs);
    navigator.serviceWorker.ready
      .then((reg) => {
        if (!settled) {
          settled = true;
          clearTimeout(timer);
          resolve(reg);
        }
      })
      .catch(() => {
        if (!settled) {
          settled = true;
          clearTimeout(timer);
          resolve(null);
        }
      });
  });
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
