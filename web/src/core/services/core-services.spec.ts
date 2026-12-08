import { createRoot, flush } from 'solid-js';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService, ApiError, SYRE_REQUEST_HEADER } from './api-client.service';
import { AppUpdateService, RECONNECTED_EVENT, isChunkLoadError } from './app-update.service';
import { AuthService, SESSION_EXPIRED_MESSAGE } from './auth.service';
import {
  ACTIVITY_DISPLAY_STORAGE_KEY,
  ChatActivityPreferenceService,
  TRACE_PINNED_STORAGE_KEY,
} from './chat-activity-preference.service';
import { ChatTransportService } from './chat-transport.service';
import { HostService, isAppPath, type HostWindow } from './host.service';
import { NotificationService } from './notification.service';
import { DESKTOP_NOTIFY_KEY, PushService, urlBase64ToUint8Array } from './push.service';
import { SessionNavService } from './session-nav.service';
import { CODE_ACCENT_STORAGE_KEY, THEME_STORAGE_KEY, ThemeService } from './theme.service';

afterEach(() => {
  vi.restoreAllMocks();
  localStorage.clear();
  sessionStorage.clear();
});

describe('Core services (Solid 2.0)', () => {
  it('constructs all services inside a reactive root without owned-scope writes or untracked reads', () => {
    const { auth, host, update, push, notifications, theme, nav, prefs, transport, dispose } = createRoot(
      (disposeRoot) => {
        const api = new ApiClientService();
        const authSvc = new AuthService(api);
        const hostSvc = new HostService(() => {}, null);
        const updateSvc = new AppUpdateService(hostSvc);
        const pushSvc = new PushService(api, hostSvc);
        const notificationsSvc = new NotificationService(hostSvc, () => {});
        const themeSvc = new ThemeService();
        const navSvc = new SessionNavService();
        const prefsSvc = new ChatActivityPreferenceService();
        const transportSvc = new ChatTransportService({ isOpen: false, sendFrame: () => false });
        return {
          auth: authSvc,
          host: hostSvc,
          update: updateSvc,
          push: pushSvc,
          notifications: notificationsSvc,
          theme: themeSvc,
          nav: navSvc,
          prefs: prefsSvc,
          transport: transportSvc,
          dispose: disposeRoot,
        };
      },
    );

    expect(auth.loading()).toBe(true);
    expect(host.isDesktopApp).toBe(false);
    expect(update.updateReady()).toBe(false);
    expect(push.loaded()).toBe(false);
    expect(theme.resolved()).toBe('dark');
    expect(nav.isOpen('')).toBe(false);
    expect(prefs.mode()).toBe('preview');
    expect(transport.isOpen).toBe(false);

    notifications.dispose();
    theme.dispose();
    host.dispose();
    dispose();
  });

  it('ApiClientService sets X-Syre-Request header and triggers AuthService session expiry on 401', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const url = String(input);
      if (url === '/api/auth/me') {
        return new Response(
          JSON.stringify({ authenticated: true, auth_required: true, user: 'bryan', provider: 'openai', model: 'gpt-5' }),
          { status: 200, headers: { 'Content-Type': 'application/json' } },
        );
      }
      return new Response(JSON.stringify({ error: 'unauthorized' }), {
        status: 401,
        headers: { 'Content-Type': 'application/json' },
      });
    });

    const { api, auth, dispose } = createRoot((disposeRoot) => {
      const apiSvc = new ApiClientService();
      const authSvc = new AuthService(apiSvc);
      return { api: apiSvc, auth: authSvc, dispose: disposeRoot };
    });

    try {
      await auth.checkAuth();
      flush();
      expect(auth.authenticated()).toBe(true);
      expect(auth.user()).toBe('bryan');

      await expect(api.getSettings()).rejects.toBeInstanceOf(ApiError);
      flush();
      expect(auth.authenticated()).toBe(false);
      expect(auth.error()).toBe(SESSION_EXPIRED_MESSAGE);

      const [, init] = fetchMock.mock.calls[0];
      expect((init?.headers as Headers).get(SYRE_REQUEST_HEADER)).toBe('1');
    } finally {
      dispose();
    }
  });

  it('HostService handles desktop overlay titlebar updates, openLink, and isAppPath', () => {
    const navigated: string[] = [];
    const posted: string[] = [];
    const listeners = new Map<string, Array<(ev: Event) => void>>();

    const win: HostWindow = {
      __syreHost: {
        platform: 'windows',
        bridge: 'webview2',
        version: '1.0.0',
        titleBar: { style: 'overlay', insetLeft: 0, insetRight: 138, controls: 'windows' },
      },
      location: { origin: 'http://127.0.0.1:8420' },
      chrome: { webview: { postMessage: (msg) => posted.push(msg) } },
      addEventListener(type, fn) {
        const list = listeners.get(type) ?? [];
        list.push(fn);
        listeners.set(type, list);
      },
      removeEventListener(type, fn) {
        const list = listeners.get(type);
        if (list) listeners.set(type, list.filter((x) => x !== fn));
      },
    };

    expect(isAppPath('/work/t1')).toBe(true);
    expect(isAppPath('//evil.com')).toBe(false);

    const { host, dispose } = createRoot((disposeRoot) => ({
      host: new HostService((p) => navigated.push(p), win),
      dispose: disposeRoot,
    }));

    try {
      expect(host.isDesktopApp).toBe(true);
      expect(host.windowControls).toBe(true);
      expect(host.titleBar()).toEqual({ insetLeft: 0, insetRight: 138, fullScreen: false });

      for (const fn of listeners.get('syrehost') ?? []) {
        fn(new CustomEvent('syrehost', { detail: { type: 'window', insetLeft: 12, insetRight: 0, fullScreen: true, maximized: true } }));
        fn(new CustomEvent('syrehost', { detail: { type: 'open', url: '/work/c1' } }));
      }
      flush();

      expect(host.titleBar()).toEqual({ insetLeft: 12, insetRight: 0, fullScreen: true });
      expect(host.maximized()).toBe(true);
      expect(navigated).toEqual(['/work/c1']);

      host.openLink('https://example.com/docs');
      expect(posted.some((m) => m.includes('"openExternal"') && m.includes('https://example.com/docs'))).toBe(true);
    } finally {
      host.dispose();
      dispose();
    }
  });

  it('AppUpdateService reloads into the new build when a lazy chunk of the old one fails, once the hub answers', async () => {
    expect(isChunkLoadError(new TypeError('Failed to fetch dynamically imported module: /assets/WorkView-AbCdEf12.js'))).toBe(true);
    expect(isChunkLoadError(new TypeError('Importing a module script failed.'))).toBe(true);
    expect(isChunkLoadError(new Error('error loading dynamically imported module'))).toBe(true);
    expect(isChunkLoadError(new Error('boom'))).toBe(false);

    // The hub is down (restarting) for the first two health checks.
    let hubUp = false;
    let healthChecks = 0;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async () => {
      healthChecks++;
      if (!hubUp) throw new TypeError('Failed to fetch');
      return new Response(JSON.stringify({ version: '0.1.0', instance: 'inst-b' }), { status: 200 });
    });
    const { update, host, dispose } = createRoot((d) => {
      const hostSvc = new HostService(() => {}, null);
      return { update: new AppUpdateService(hostSvc), host: hostSvc, dispose: d };
    });
    try {
      const reloaded = vi.fn();
      update.reloadPage = reloaded;
      const stop = update.watchChunkErrors();
      const ev = new Event('vite:preloadError', { cancelable: true });
      window.dispatchEvent(ev);
      flush();
      expect(ev.defaultPrevented).toBe(true);
      expect(update.unrecoverable()).toBe(true);
      // No reload while the hub does not answer: that would load the browser's error page.
      await vi.waitFor(() => expect(healthChecks).toBeGreaterThanOrEqual(2), { timeout: 3000 });
      expect(reloaded).not.toHaveBeenCalled();
      // A second failure while it waits asks nothing more.
      window.dispatchEvent(new Event('vite:preloadError', { cancelable: true }));
      hubUp = true;
      await vi.waitFor(() => expect(reloaded).toHaveBeenCalledTimes(1), { timeout: 3000 });
      // A failure within a minute of that reload does not loop: the prompt stays up instead.
      window.dispatchEvent(new Event('vite:preloadError', { cancelable: true }));
      await vi.waitFor(() => expect(update.updateReady()).toBe(true));
      expect(reloaded).toHaveBeenCalledTimes(1);
      stop();
    } finally {
      host.dispose();
      dispose();
    }
  });

  it('AppUpdateService watches /api/health in desktop mode and registerSW in browser mode', async () => {
    const win: HostWindow = {
      __syreHost: { platform: 'macos', bridge: 'webkit', version: '1.0.0' },
      webkit: { messageHandlers: { syre: { postMessage: () => {} } } },
      addEventListener: () => {},
      removeEventListener: () => {},
    };

    let healthCount = 0;
    vi.spyOn(globalThis, 'fetch').mockImplementation(async () => {
      healthCount++;
      const instance = healthCount === 1 ? 'inst-a' : 'inst-b';
      return new Response(JSON.stringify({ version: '0.1.0', instance }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    });

    let needRefreshCb: (() => void) | undefined;
    const updateSwMock = vi.fn(async () => {});

    const { desktopHost, desktopUpdate, browserUpdate, dispose } = createRoot((disposeRoot) => {
      const dHost = new HostService(() => {}, win);
      const dUpdate = new AppUpdateService(dHost);
      const bHost = new HostService(() => {}, null);
      const bUpdate = new AppUpdateService(bHost, (opts) => {
        needRefreshCb = opts?.onNeedRefresh;
        return updateSwMock;
      });
      return { desktopHost: dHost, desktopUpdate: dUpdate, browserUpdate: bUpdate, dispose: disposeRoot };
    });

    try {
      const reloaded = vi.fn();
      desktopUpdate.reloadPage = reloaded;

      const stopDesktop = desktopUpdate.start();
      await Promise.resolve();
      await Promise.resolve();
      window.dispatchEvent(new Event(RECONNECTED_EVENT));
      await new Promise((r) => setTimeout(r, 10));
      expect(reloaded).toHaveBeenCalledTimes(1);
      stopDesktop();

      const stopBrowser = browserUpdate.start();
      needRefreshCb?.();
      flush();
      expect(browserUpdate.updateReady()).toBe(true);
      await browserUpdate.reload();
      expect(updateSwMock).toHaveBeenCalledWith(true);
      stopBrowser();
    } finally {
      desktopHost.dispose();
      dispose();
    }
  });

  it('ThemeService applies theme to documentElement via 2-arg createEffect and persists preference', () => {
    const { theme, dispose } = createRoot((disposeRoot) => ({
      theme: new ThemeService(),
      dispose: disposeRoot,
    }));

    try {
      expect(document.documentElement.dataset['theme']).toBe('dark');
      expect(theme.codeAccent()).toBe('periwinkle');
      expect(document.documentElement.dataset['codeAccent']).toBe('periwinkle');

      theme.setPreference('light');
      theme.setCodeAccent('cyan');
      flush();
      expect(theme.resolved()).toBe('light');
      expect(theme.isDark()).toBe(false);
      expect(document.documentElement.dataset['theme']).toBe('light');
      expect(localStorage.getItem(THEME_STORAGE_KEY)).toBe('light');
      expect(theme.codeAccent()).toBe('cyan');
      expect(document.documentElement.dataset['codeAccent']).toBe('cyan');
      expect(localStorage.getItem(CODE_ACCENT_STORAGE_KEY)).toBe('cyan');
    } finally {
      theme.dispose();
      dispose();
    }
  });

  it('ChatActivityPreferenceService toggles mode and tracePinned and persists', () => {
    const { prefs, dispose } = createRoot((disposeRoot) => ({
      prefs: new ChatActivityPreferenceService(),
      dispose: disposeRoot,
    }));

    try {
      expect(prefs.isPreview()).toBe(true);
      prefs.toggleMode();
      flush();
      expect(prefs.isCompact()).toBe(true);
      expect(localStorage.getItem(ACTIVITY_DISPLAY_STORAGE_KEY)).toBe('compact');

      prefs.toggleTracePinned();
      flush();
      expect(prefs.tracePinned()).toBe(true);
      expect(localStorage.getItem(TRACE_PINNED_STORAGE_KEY)).toBe('true');
    } finally {
      dispose();
    }
  });

  it('PushService decodes VAPID base64url keys and supports desktop syre-desktop flow', async () => {
    const bytes = urlBase64ToUint8Array('AQID');
    expect(Array.from(bytes)).toEqual([1, 2, 3]);

    const win: HostWindow = {
      __syreHost: { platform: 'macos', bridge: 'webkit', version: '1.0.0' },
      webkit: { messageHandlers: { syre: { postMessage: () => {} } } },
      addEventListener: () => {},
      removeEventListener: () => {},
    };

    const { host, push, dispose } = createRoot((disposeRoot) => {
      const api = new ApiClientService();
      vi.spyOn(api, 'addPushSubscription').mockResolvedValue({ ok: true });
      const hostSvc = new HostService(() => {}, win);
      vi.spyOn(hostSvc, 'requestPermission').mockResolvedValue('granted');
      const pushSvc = new PushService(api, hostSvc);
      return { host: hostSvc, push: pushSvc, dispose: disposeRoot };
    });

    try {
      await push.enable();
      flush();
      expect(push.subscribed()).toBe(true);
      expect(localStorage.getItem(DESKTOP_NOTIFY_KEY)).toBe('1');
    } finally {
      host.dispose();
      dispose();
    }
  });
});
