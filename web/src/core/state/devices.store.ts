import { createMemo, createSignal, untrack, type Accessor, type Setter } from 'solid-js';
import type { Device } from '../models/device.models';
import type { ApiClientService } from '../services/api-client.service';
import { compareTimes } from '../../shared/time-order';

/** Newest use first, like the hub's list. */
function byLastUsed(a: Device, b: Device): number {
  return compareTimes(b.last_used_at, a.last_used_at) || b.id.localeCompare(a.id);
}

/**
 * Settings → Devices: the signed-in devices, kept live by fleet.update frames of kind
 * "device" (paired, renamed, created) and "device_revoked".
 */
export class DevicesStore {
  private readonly byId: Accessor<Record<string, Device>>;
  private readonly setById: Setter<Record<string, Device>>;
  readonly currentId: Accessor<string>;
  private readonly setCurrentId: Setter<string>;
  readonly idleDays: Accessor<number>;
  private readonly setIdleDays: Setter<number>;
  readonly authRequired: Accessor<boolean>;
  private readonly setAuthRequired: Setter<boolean>;
  readonly loaded: Accessor<boolean>;
  private readonly setLoaded: Setter<boolean>;
  readonly error: Accessor<string>;
  private readonly setError: Setter<string>;
  /** The most recent device that appeared live (Add a device watches this). */
  readonly lastAdded: Accessor<Device | null>;
  private readonly setLastAdded: Setter<Device | null>;

  readonly devices: Accessor<Device[]>;

  constructor(private readonly api: ApiClientService) {
    const [byId, setById] = createSignal<Record<string, Device>>({});
    this.byId = byId;
    this.setById = setById;
    const [currentId, setCurrentId] = createSignal('');
    this.currentId = currentId;
    this.setCurrentId = setCurrentId;
    const [idleDays, setIdleDays] = createSignal(90);
    this.idleDays = idleDays;
    this.setIdleDays = setIdleDays;
    const [authRequired, setAuthRequired] = createSignal(true);
    this.authRequired = authRequired;
    this.setAuthRequired = setAuthRequired;
    const [loaded, setLoaded] = createSignal(false);
    this.loaded = loaded;
    this.setLoaded = setLoaded;
    const [error, setError] = createSignal('');
    this.error = error;
    this.setError = setError;
    const [lastAdded, setLastAdded] = createSignal<Device | null>(null);
    this.lastAdded = lastAdded;
    this.setLastAdded = setLastAdded;

    this.devices = createMemo(() =>
      Object.values(this.byId())
        .map((d) => ({ ...d, current: d.id === this.currentId() }))
        .sort(byLastUsed),
    );
  }

  /**
   * Loads the list. A reload (the socket reconnected) reports the newest device that
   * appeared meanwhile as lastAdded, as its live frame would have.
   */
  async load(): Promise<void> {
    const before = untrack(() => (this.loaded() ? this.byId() : null));
    try {
      const res = await this.api.listDevices();
      const map: Record<string, Device> = {};
      for (const d of res.devices) map[d.id] = d;
      this.setById(map);
      if (before) {
        const added = res.devices
          .filter((d) => !before[d.id])
          .sort((a, b) => compareTimes(a.created_at, b.created_at));
        const newest = added.at(-1);
        if (newest) this.setLastAdded(newest);
      }
      this.setCurrentId(res.current_device_id || '');
      this.setIdleDays(res.idle_days || 90);
      this.setAuthRequired(res.auth_required !== false);
      this.setError('');
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Failed to load devices');
    } finally {
      this.setLoaded(true);
    }
  }

  apply(d: Device): void {
    let isNew = false;
    this.setById((m) => {
      isNew = !m[d.id];
      return { ...m, [d.id]: { ...m[d.id], ...d } };
    });
    if (isNew) this.setLastAdded(d);
  }

  remove(id: string): void {
    this.setById((m) => {
      if (!m[id]) return m;
      const next = { ...m };
      delete next[id];
      return next;
    });
  }

  async rename(id: string, name: string): Promise<void> {
    const d = await this.api.renameDevice(id, name);
    this.apply(d);
  }

  async revoke(id: string): Promise<void> {
    await this.api.revokeDevice(id);
    this.remove(id);
  }
}
