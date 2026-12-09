import { createRoot } from 'solid-js';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ApiClientService } from './api-client.service';
import { HostService } from './host.service';
import { PushService, urlBase64ToUint8Array } from './push.service';

describe('PushService.enable', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('replaces a browser subscription made for another hub key (F11)', async () => {
    const oldSub = {
      options: { applicationServerKey: urlBase64ToUint8Array('BAUG').buffer },
      unsubscribe: vi.fn(async () => true),
      toJSON: () => ({ endpoint: 'https://push.example/old' }),
    };
    const newSub = { options: {}, unsubscribe: vi.fn(), toJSON: () => ({ endpoint: 'https://push.example/new' }) };
    const pushManager = {
      getSubscription: vi.fn(async () => oldSub),
      subscribe: vi.fn(async (_opts: PushSubscriptionOptionsInit) => newSub),
    };
    vi.stubGlobal('PushManager', function PushManager() {});
    Object.defineProperty(navigator, 'serviceWorker', {
      configurable: true,
      value: { getRegistration: async () => ({ pushManager }) },
    });

    const { push, added, dispose } = createRoot((d) => {
      const api = new ApiClientService();
      vi.spyOn(api, 'getPushConfig').mockResolvedValue({ public_key: 'AQID', endpoints: [], prefs: {} } as never);
      const added = vi.spyOn(api, 'addPushSubscription').mockResolvedValue({ ok: true });
      return { push: new PushService(api, new HostService(() => {}, null)), added, dispose: d };
    });
    try {
      await push.enable();
      expect(oldSub.unsubscribe).toHaveBeenCalled();
      const opts = pushManager.subscribe.mock.calls[0]?.[0];
      expect(Array.from(opts?.applicationServerKey as Uint8Array)).toEqual([1, 2, 3]);
      expect(added.mock.calls[0][0]).toEqual({ endpoint: 'https://push.example/new' });
    } finally {
      delete (navigator as unknown as Record<string, unknown>).serviceWorker;
      dispose();
    }
  });
});
