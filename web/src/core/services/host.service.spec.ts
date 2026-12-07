import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService } from './api-client.service';
import { HostService, type HostWindow, hostInfo, isAppPath } from './host.service';
import { DESKTOP_NOTIFY_KEY, PushService, desktopEndpoint } from './push.service';

/** A stand-in for the desktop app's web view: records posts, dispatches its events. */
class FakeHostWindow extends EventTarget {
  posted: Record<string, unknown>[] = [];
  answer: string | null = 'granted';
  __syreHost: unknown;
  webkit?: unknown;
  chrome?: unknown;

  constructor(bridge: 'webkit' | 'webview2' = 'webkit') {
    super();
    this.__syreHost = Object.freeze({
      platform: bridge === 'webkit' ? 'macos' : 'windows',
      bridge,
      version: '1.0.0',
    });
    const postMessage = (json: string) => {
      const msg = JSON.parse(json) as Record<string, unknown>;
      this.posted.push(msg);
      if ((msg['type'] === 'permission' || msg['type'] === 'requestPermission') && this.answer) {
        queueMicrotask(() => this.emit({ type: 'permission', id: msg['id'], state: this.answer }));
      }
    };
    if (bridge === 'webkit') this.webkit = { messageHandlers: { syre: { postMessage } } };
    else this.chrome = { webview: { postMessage } };
  }

  emit(detail: unknown): void {
    this.dispatchEvent(new CustomEvent('syrehost', { detail }));
  }
}

function setup(win: unknown) {
  const router = { navigateByUrl: vi.fn(async () => true) };
  const api = {
    getPushConfig: vi.fn(async () => ({ public_key: 'k', endpoints: [] as string[], prefs: {} })),
    addPushSubscription: vi.fn(async () => ({ ok: true })),
    removePushSubscription: vi.fn(async () => ({ ok: true })),
  };
  const sw = {
    isEnabled: false,
    requestSubscription: vi.fn(),
    unsubscribe: vi.fn(async () => undefined),
    subscription: { subscribe: vi.fn() },
  };
  current = { win: win as HostWindow, router, api };
  return { router, api, sw };
}

/** What setup() made: the window, router and API the services under test get. */
let current: {
  win: HostWindow;
  router: { navigateByUrl: (url: string) => Promise<boolean> };
  api: unknown;
} | null = null;
const made: HostService[] = [];

/** A HostService on setup()'s window, navigating with its router. */
function makeHost(): HostService {
  const c = current!;
  const host = new HostService((path) => void c.router.navigateByUrl(path), c.win);
  made.push(host);
  return host;
}

/** A PushService on setup()'s API and a HostService on its window. */
function makePush(): PushService {
  return new PushService(current!.api as ApiClientService, makeHost());
}

function resetServices(): void {
  made.splice(0).forEach((h) => h.dispose());
  current = null;
}

describe('HostService (SYR-MAZXQ)', () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => resetServices());

  it('is a plain browser without __syreHost', async () => {
    setup({ addEventListener: () => undefined });
    const host = makeHost();
    expect(host.isDesktopApp).toBe(false);
    expect(await host.permission()).toBe('denied');
    expect(
      hostInfo({
        addEventListener: () => undefined,
        __syreHost: { platform: 'macos', bridge: 'other', version: '' },
      } as never),
    ).toBeNull();
  });

  it('posts notifications over the WebKit bridge with an app path only', () => {
    const win = new FakeHostWindow('webkit');
    setup(win);
    const host = makeHost();
    expect(host.isDesktopApp).toBe(true);
    host.notify({
      title: 'claude finished',
      body: 'mac · repo',
      tag: 'session:t1',
      url: '/work/t1',
    });
    host.notify({ title: 'x', body: '', url: 'https://evil.example/' });
    expect(win.posted).toEqual([
      {
        type: 'notify',
        title: 'claude finished',
        body: 'mac · repo',
        tag: 'session:t1',
        url: '/work/t1',
      },
      { type: 'notify', title: 'x', body: '', tag: '', url: '/' },
    ]);
  });

  it('answers permission questions over WebView2', async () => {
    const win = new FakeHostWindow('webview2');
    setup(win);
    const host = makeHost();
    expect(await host.requestPermission()).toBe('granted');
    win.answer = 'denied';
    expect(await host.permission()).toBe('denied');
    expect(win.posted.map((m) => m['type'])).toEqual(['requestPermission', 'permission']);
  });

  it('opens a notification click in the window, only for app paths', () => {
    const win = new FakeHostWindow();
    const { router } = setup(win);
    makeHost();
    win.emit({ type: 'open', url: '/work/t1' });
    win.emit({ type: 'open', url: '//evil.example/x' });
    win.emit({ type: 'open', url: 'javascript:alert(1)' });
    expect(router.navigateByUrl).toHaveBeenCalledTimes(1);
    expect(router.navigateByUrl).toHaveBeenCalledWith('/work/t1');
    expect(isAppPath('/inbox/c1')).toBe(true);
    expect(isAppPath('/\\evil')).toBe(false);
  });

  it('forwards contextMenuFallback events to subscribers until unsubscribed', () => {
    const win = new FakeHostWindow('webview2');
    setup(win);
    const host = makeHost();
    const listener = vi.fn();
    const stop = host.onContextMenuFallback(listener);
    win.emit({ type: 'contextMenuFallback' });
    expect(listener).toHaveBeenCalledTimes(1);
    stop();
    win.emit({ type: 'contextMenuFallback' });
    expect(listener).toHaveBeenCalledTimes(1);
  });
});

describe('the title bar the page draws (SYR-JZ082)', () => {
  afterEach(() => {
    resetServices();
    document.body.innerHTML = '';
  });

  function overlayWindow() {
    const win = new FakeHostWindow('webkit') as FakeHostWindow & { document?: Document };
    win.__syreHost = Object.freeze({
      platform: 'macos',
      bridge: 'webkit',
      version: '1.0.0',
      titleBar: { style: 'overlay', insetLeft: 84 },
    });
    win.document = document;
    return win;
  }

  function press(win: EventTarget, target: Element, init: MouseEventInit = {}) {
    const ev = new MouseEvent('mousedown', { button: 0, detail: 1, cancelable: true, ...init });
    Object.defineProperty(ev, 'target', { value: target });
    win.dispatchEvent(ev);
    return ev;
  }

  it('has none in a browser or without titleBar', () => {
    setup(new FakeHostWindow('webkit'));
    expect(makeHost().titleBar()).toBeNull();
  });

  it('starts from the injected inset and follows window events', () => {
    const win = overlayWindow();
    setup(win);
    const host = makeHost();
    expect(host.titleBar()).toEqual({ insetLeft: 84, insetRight: 0, fullScreen: false });
    win.emit({ type: 'window', insetLeft: 70, insetRight: 44, fullScreen: false });
    flush();
    expect(host.titleBar()).toEqual({ insetLeft: 70, insetRight: 44, fullScreen: false });
    win.emit({ type: 'window', insetLeft: 0, insetRight: 0, fullScreen: true });
    flush();
    expect(host.titleBar()).toEqual({ insetLeft: 0, insetRight: 0, fullScreen: true });
    win.emit({ type: 'window', insetLeft: 'x', insetRight: -5 });
    flush();
    expect(host.titleBar()).toEqual({ insetLeft: 0, insetRight: 0, fullScreen: false });
  });

  it('supports right-only and split insets on init (Linux GNOME / Pantheon)', () => {
    const win = new FakeHostWindow('webkit') as FakeHostWindow & { document?: Document };
    win.__syreHost = Object.freeze({
      platform: 'linux',
      bridge: 'webkit',
      version: '1.0.0',
      titleBar: { style: 'overlay', insetLeft: 38, insetRight: 42 },
    });
    win.document = document;
    setup(win);
    const host = makeHost();
    expect(host.titleBar()).toEqual({ insetLeft: 38, insetRight: 42, fullScreen: false });
  });

  it("drags from the bar's empty space, never from its controls", () => {
    const win = overlayWindow();
    setup(win);
    makeHost();
    document.body.innerHTML =
      '<header data-sy-titlebar><span id="text">3 working</span><button id="btn"><svg id="icon"></svg></button></header><main id="main"></main>';
    const $ = (id: string) => document.getElementById(id)!;

    expect(press(win, $('text')).defaultPrevented).toBe(true);
    press(win, $('text'), { detail: 2 });
    press(win, $('icon'));
    press(win, $('main'), { clientY: 4 }); // the page has a bar, so the top is just content
    press(win, $('text'), { button: 2 });
    expect(win.posted).toEqual([{ type: 'windowDrag' }, { type: 'windowDoubleClick' }]);
  });

  it("reports the bar's height once per change", () => {
    const ros: ResizeObserverCallback[] = [];
    const orig = globalThis.ResizeObserver;
    globalThis.ResizeObserver = class {
      constructor(cb: ResizeObserverCallback) {
        ros.push(cb);
      }
      observe() {}
      disconnect() {}
      unobserve() {}
    } as unknown as typeof ResizeObserver;
    try {
      const win = overlayWindow();
      setup(win);
      const host = makeHost();
      let h = 39;
      const el = { getBoundingClientRect: () => ({ height: h }) } as unknown as HTMLElement;
      host.observeTitleBar(el);
      ros[0]([], {} as ResizeObserver);
      h = 44.4;
      ros[0]([], {} as ResizeObserver);
      expect(win.posted).toEqual([
        { type: 'titleBarHeight', height: 39 },
        { type: 'titleBarHeight', height: 44 },
      ]);
    } finally {
      globalThis.ResizeObserver = orig;
    }
  });

  it('drags from the top of a page without a bar', () => {
    const win = overlayWindow();
    setup(win);
    makeHost();
    document.body.innerHTML = '<main id="main"><a id="link" href="/">x</a></main>';
    press(win, document.getElementById('main')!, { clientY: 10 });
    press(win, document.getElementById('main')!, { clientY: 40 });
    press(win, document.getElementById('link')!, { clientY: 10 });
    expect(win.posted).toEqual([{ type: 'windowDrag' }]);
  });
});

describe('window.open in the desktop app', () => {
  afterEach(() => resetServices());

  it('opens other sites outside the app, and the hub inside, also through a blank window', () => {
    const win = new FakeHostWindow() as FakeHostWindow & {
      location: { origin: string };
      open?: (u?: string) => unknown;
    };
    win.location = { origin: 'http://127.0.0.1:8420' };
    const { router } = setup(win);
    makeHost();
    expect(win.open!('https://github.com/BryanSant/syre/pull/1')).toBeNull();
    // xterm's link handler: window.open(), then location.href.
    const w = win.open!() as { opener: unknown; location: { href: string } };
    w.opener = null;
    w.location.href = 'https://example.com/docs';
    win.open!('http://127.0.0.1:8420/work/t1?x=1');
    win.open!('javascript:alert(1)');
    expect(win.posted).toEqual([
      { type: 'openExternal', url: 'https://github.com/BryanSant/syre/pull/1' },
      { type: 'openExternal', url: 'https://example.com/docs' },
    ]);
    expect(router.navigateByUrl).toHaveBeenCalledWith('/work/t1?x=1');
  });
});

describe('PushService in the desktop app', () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => resetServices());

  it('subscribes with a syre-desktop endpoint, no service worker, no install step', async () => {
    const win = new FakeHostWindow();
    const { api, sw } = setup(win);
    const push = makePush();
    expect(push.desktopApp).toBe(true);
    expect(push.supported()).toBe(true);
    expect(push.needsInstall()).toBe(false);
    await push.enable();
    const endpoint = desktopEndpoint();
    expect(endpoint).toMatch(/^syre-desktop:[A-Za-z0-9-]{8,64}$/);
    expect(api.addPushSubscription).toHaveBeenCalledWith({ endpoint }, {});
    expect(sw.requestSubscription).not.toHaveBeenCalled();
    expect(push.subscribed()).toBe(true);
    expect(localStorage.getItem(DESKTOP_NOTIFY_KEY)).toBe('1');
    // The endpoint is stable across loads.
    expect(desktopEndpoint()).toBe(endpoint);
    await push.disable();
    expect(api.removePushSubscription).toHaveBeenCalledWith(endpoint);
    expect(sw.unsubscribe).not.toHaveBeenCalled();
    expect(localStorage.getItem(DESKTOP_NOTIFY_KEY)).toBeNull();
  });

  it('stays off when the OS denies notifications', async () => {
    const win = new FakeHostWindow();
    win.answer = 'denied';
    const { api } = setup(win);
    const push = makePush();
    await push.enable();
    expect(api.addPushSubscription).not.toHaveBeenCalled();
    expect(push.subscribed()).toBe(false);
    expect(push.error()).toContain('system settings');
  });

  it('knows a subscription the hub has for this app', async () => {
    const win = new FakeHostWindow();
    const { api } = setup(win);
    api.getPushConfig.mockResolvedValue({
      public_key: 'k',
      endpoints: [desktopEndpoint()],
      prefs: {},
    });
    const push = makePush();
    await push.load();
    expect(push.subscribed()).toBe(true);
    expect(push.permission()).toBe('granted');
  });
});
