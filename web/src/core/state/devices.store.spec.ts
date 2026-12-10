import { flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import type { Device } from '../models/device.models';
import type { ApiClientService } from '../services/api-client.service';
import { DevicesStore } from './devices.store';

function device(id: string, createdAt: string): Device {
  return {
    id,
    sid: `dv${id}`,
    name: id,
    kind: 'browser',
    created_at: createdAt,
    last_used_at: createdAt,
    expires_at: '2027-03-01T00:00:00Z',
    current: false,
    expired: false,
  };
}

describe('DevicesStore.load', () => {
  it('reports the newest device that appeared since the last load as lastAdded, as its missed live frame would have', async () => {
    let devices = [device('laptop', '2026-12-01T00:00:00Z')];
    const api = {
      listDevices: vi.fn(async () => ({ devices, current_device_id: 'laptop', idle_days: 90, auth_required: true })),
    } as unknown as ApiClientService;
    const store = new DevicesStore(api);

    await store.load();
    flush();
    // The first load is the list as it is, nothing new.
    expect(store.lastAdded()).toBeNull();

    devices = [...devices, device('tablet', '2026-12-09T10:00:00Z'), device('phone', '2026-12-09T11:00:00Z')];
    await store.load();
    flush();
    expect(store.lastAdded()?.id).toBe('phone');
    expect(store.devices().map((d) => d.id).sort()).toEqual(['laptop', 'phone', 'tablet']);
  });
});
