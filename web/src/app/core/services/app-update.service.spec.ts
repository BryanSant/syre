import { DestroyRef } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { SwUpdate, VersionEvent } from '@angular/service-worker';
import { Subject } from 'rxjs';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppUpdateService } from './app-update.service';
import { HostService } from './host.service';
import { RECONNECTED_EVENT } from './syre-socket.service';

describe('AppUpdateService', () => {
  let versionUpdates: Subject<VersionEvent>;
  let unrecoverable: Subject<unknown>;
  let sw: {
    isEnabled: boolean;
    versionUpdates: Subject<VersionEvent>;
    unrecoverable: Subject<unknown>;
    checkForUpdate: ReturnType<typeof vi.fn>;
    activateUpdate: ReturnType<typeof vi.fn>;
  };
  const destroyRef = { onDestroy: () => undefined } as unknown as DestroyRef;

  beforeEach(() => {
    versionUpdates = new Subject();
    unrecoverable = new Subject();
    sw = {
      isEnabled: true,
      versionUpdates,
      unrecoverable,
      checkForUpdate: vi.fn(async () => false),
      activateUpdate: vi.fn(async () => true),
    };
    TestBed.configureTestingModule({ providers: [{ provide: SwUpdate, useValue: sw }] });
  });

  afterEach(() => TestBed.resetTestingModule());

  it('prompts once a new version is ready', () => {
    const svc = TestBed.inject(AppUpdateService);
    svc.start(destroyRef);
    expect(sw.checkForUpdate).toHaveBeenCalled();
    expect(svc.updateReady()).toBe(false);

    versionUpdates.next({ type: 'VERSION_DETECTED', version: { hash: 'b' } } as VersionEvent);
    expect(svc.updateReady()).toBe(false);

    versionUpdates.next({
      type: 'VERSION_READY',
      currentVersion: { hash: 'a' },
      latestVersion: { hash: 'b' },
    } as VersionEvent);
    expect(svc.updateReady()).toBe(true);
  });

  it('flags an unrecoverable state', () => {
    const svc = TestBed.inject(AppUpdateService);
    svc.start(destroyRef);
    unrecoverable.next({ type: 'UNRECOVERABLE_STATE', reason: 'gone' });
    expect(svc.unrecoverable()).toBe(true);
  });

  it('is inert when the service worker is disabled', () => {
    sw.isEnabled = false;
    const svc = TestBed.inject(AppUpdateService);
    svc.start(destroyRef);
    expect(sw.checkForUpdate).not.toHaveBeenCalled();
  });

  it('in the desktop app, reloads itself when it reconnects to another hub instance or version', async () => {
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: SwUpdate, useValue: { ...sw, isEnabled: false } },
        { provide: HostService, useValue: { isDesktopApp: true } },
      ],
    });
    sessionStorage.clear();
    let health = { version: '1.0.0', instance: 'a' };
    const fetchMock = vi.fn(async () => ({ ok: true, json: async () => health }));
    vi.stubGlobal('fetch', fetchMock);
    try {
      const svc = TestBed.inject(AppUpdateService);
      const reloads = vi.fn();
      svc.reloadPage = reloads;
      svc.start(destroyRef);
      await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
      // A reconnect to the same instance: nothing.
      window.dispatchEvent(new Event(RECONNECTED_EVENT));
      await vi.waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
      expect(reloads).not.toHaveBeenCalled();
      // The hub restarted (same version): a hard reload, no prompt.
      health = { version: '1.0.0', instance: 'b' };
      window.dispatchEvent(new Event(RECONNECTED_EVENT));
      await vi.waitFor(() => expect(reloads).toHaveBeenCalledTimes(1));
      expect(svc.updateReady()).toBe(false);
      // Again within a minute (a hub that keeps restarting): the prompt, not a loop.
      health = { version: '1.1.0', instance: 'c' };
      document.dispatchEvent(new Event('visibilitychange'));
      await vi.waitFor(() => expect(svc.updateReady()).toBe(true));
      expect(reloads).toHaveBeenCalledTimes(1);
      expect(sw.checkForUpdate).not.toHaveBeenCalled();
    } finally {
      vi.unstubAllGlobals();
      sessionStorage.clear();
    }
  });

  it('in the desktop app, purges stray service workers/caches and uses native hardReload', async () => {
    const unregister = vi.fn(async () => true);
    const cacheDelete = vi.fn(async () => true);
    const hardReload = vi.fn(() => true);
    TestBed.resetTestingModule();
    TestBed.configureTestingModule({
      providers: [
        { provide: SwUpdate, useValue: { ...sw, isEnabled: false } },
        { provide: HostService, useValue: { isDesktopApp: true, hardReload } },
      ],
    });
    vi.stubGlobal('caches', {
      keys: vi.fn(async () => ['ngsw:db:control']),
      delete: cacheDelete,
    });
    const origSW = Object.getOwnPropertyDescriptor(navigator, 'serviceWorker');
    Object.defineProperty(navigator, 'serviceWorker', {
      configurable: true,
      value: { getRegistrations: vi.fn(async () => [{ unregister }]) },
    });
    vi.stubGlobal('fetch', vi.fn(async () => ({ ok: true, json: async () => ({ version: '1.0.0', instance: 'a' }) })));
    try {
      const svc = TestBed.inject(AppUpdateService);
      svc.start(destroyRef);
      await vi.waitFor(() => {
        expect(unregister).toHaveBeenCalledTimes(1);
        expect(cacheDelete).toHaveBeenCalledWith('ngsw:db:control');
      });
      await svc.reload();
      await vi.waitFor(() => expect(hardReload).toHaveBeenCalledTimes(1));
    } finally {
      if (origSW) {
        Object.defineProperty(navigator, 'serviceWorker', origSW);
      } else {
        delete (navigator as unknown as Record<string, unknown>)['serviceWorker'];
      }
      vi.unstubAllGlobals();
    }
  });
});
