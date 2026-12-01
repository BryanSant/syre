import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { UpdateStatus } from '../models/update.models';
import { ApiClientService } from '../services/api-client.service';
import { UpdateStore, busyLine, clock, secondsUntil } from './update.store';
import { machineLine } from '../../features/update/update-dialog.component';

const status = (over: Partial<UpdateStatus> = {}): UpdateStatus => ({
  rev: 0,
  current: '0.6.0',
  available: false,
  phase: 'up_to_date',
  updatable: true,
  machines: [],
  settings: { deadline_minutes: 10, auto_resume: true },
  ...over,
});

describe('update helpers', () => {
  it('says what an update interrupts', () => {
    expect(busyLine({ chats: 2, tasks: 1, jobs: 0 })).toBe('2 chats will pause and resume, 1 terminal task will stop');
    expect(busyLine({ chats: 0, tasks: 0, jobs: 0 })).toBe('');
  });

  it('formats countdowns', () => {
    expect(clock(245)).toBe('4:05');
    expect(clock(3723)).toBe('1:02:03');
    expect(secondsUntil(new Date(1000 + 90_000).toISOString(), 1000)).toBe(90);
    expect(secondsUntil(undefined, 0)).toBe(0);
  });

  it('describes each machine state', () => {
    const base = { worker_id: 'w', name: 'box', version: '0.5.0', chats: 0, tasks: 0, jobs: 0 };
    expect(machineLine({ ...base, state: 'current' }, '0.6.0')).toBe('On 0.6.0');
    expect(machineLine({ ...base, state: 'waiting', chats: 1 }, '0.6.0')).toContain('1 chat will pause and resume');
    expect(machineLine({ ...base, state: 'updating', detail: 'Downloading', done: 50, total: 100 }, '0.6.0')).toBe('Downloading 50%');
    expect(machineLine({ ...base, state: 'failed', detail: 'boom' }, '0.6.0')).toBe('boom');
  });
});

describe('UpdateStore', () => {
  let api: Record<string, ReturnType<typeof vi.fn>>;

  beforeEach(() => {
    api = {
      getUpdate: vi.fn(async () => status()),
      checkUpdate: vi.fn(async () => status({ phase: 'checking' })),
      applyUpdate: vi.fn(async () => status()),
      putUpdateSettings: vi.fn(async () => status()),
    };
    TestBed.configureTestingModule({ providers: [{ provide: ApiClientService, useValue: api }] });
  });

  afterEach(() => TestBed.resetTestingModule());

  it('loads the status and tracks machines closed for an update', async () => {
    const store = TestBed.inject(UpdateStore);
    await store.load();
    expect(store.status()?.phase).toBe('up_to_date');
    store.apply(
      status({
        machines: [
          { worker_id: 'a', name: 'a', version: '0.5.0', state: 'waiting', chats: 1, tasks: 0, jobs: 0 },
          { worker_id: 'b', name: 'b', version: '0.6.0', state: 'current', chats: 0, tasks: 0, jobs: 0 },
          { worker_id: 'c', name: 'c', version: '0.5.0', state: 'offline', chats: 0, tasks: 0, jobs: 0 },
        ],
      }),
    );
    expect(store.pending().map((m) => m.worker_id)).toEqual(['a']);
    expect(store.closed().map((m) => m.worker_id)).toEqual(['a']);
    store.apply(status());
  });

  it('keeps the newest status when a late answer arrives', () => {
    const store = TestBed.inject(UpdateStore);
    store.apply(status({ rev: 5, phase: 'no_release' }));
    store.apply(status({ rev: 4, phase: 'checking' }));
    expect(store.status()?.phase).toBe('no_release');
  });

  it('checks, updates now and saves settings through the hub', async () => {
    const store = TestBed.inject(UpdateStore);
    await store.check();
    expect(api['checkUpdate']).toHaveBeenCalled();
    expect(store.status()?.phase).toBe('checking');
    await store.updateNow();
    expect(api['applyUpdate']).toHaveBeenCalled();
    await store.saveSettings({ deadline_minutes: 5, auto_resume: false });
    expect(api['putUpdateSettings']).toHaveBeenCalledWith({ deadline_minutes: 5, auto_resume: false });
  });
});
