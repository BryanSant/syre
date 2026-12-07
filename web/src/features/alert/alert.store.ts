import type { ApiClientService } from '../../core/services/api-client.service';
import { ApiError } from '../../core/services/api-client.service';
import { writableSignal } from '../../core/state/orchestrator.store';
import type { AlertSource, Firing, SourceInput } from './alert.models';

/**
 * The alert domain's REST API (internal/alert/alerthttp; a person's session only). Bodies are
 * strict on the hub; credentials go in and never come out.
 */
export class AlertApiService {
  constructor(private readonly api: ApiClientService) {}

  /** A project's sources (every project's with none). */
  list(projectId?: string): Promise<{ sources: AlertSource[] }> {
    return this.api.request(`/api/alert-sources${projectId ? `?project=${encodeURIComponent(projectId)}` : ''}`);
  }

  get(id: string): Promise<{ source: AlertSource; firing: Firing[] }> {
    return this.api.request(`/api/alert-sources/${encodeURIComponent(id)}`);
  }

  create(input: SourceInput): Promise<AlertSource> {
    return this.api.request('/api/alert-sources', { method: 'POST', body: JSON.stringify(input) });
  }

  update(id: string, input: SourceInput): Promise<AlertSource> {
    return this.api.request(`/api/alert-sources/${encodeURIComponent(id)}`, { method: 'PATCH', body: JSON.stringify(input) });
  }

  delete(id: string): Promise<{ ok: boolean }> {
    return this.api.request(`/api/alert-sources/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  /** Polls it now: {source, firing}, or a 502 whose details carry the source. */
  poll(id: string): Promise<{ source: AlertSource; firing: Firing[] }> {
    return this.api.request(`/api/alert-sources/${encodeURIComponent(id)}/poll`, { method: 'POST', body: '{}' });
  }
}

function errorText(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

/**
 * Alert sources in the web app, per project a view loaded, with what each has firing once
 * its detail was read. Kept live by fleet.update frames of kind "alert_source".
 */
export class AlertStore {
  private readonly byId = writableSignal<Record<string, AlertSource>>({});
  private readonly firingById = writableSignal<Record<string, Firing[]>>({});
  private readonly loadedProjects = writableSignal<Record<string, boolean>>({});
  readonly error = writableSignal('');
  /** Sources a call is in flight for, by id. */
  readonly busy = writableSignal<Record<string, boolean>>({});

  constructor(private readonly api: AlertApiService) {}

  sourcesFor(projectId: string): AlertSource[] {
    return Object.values(this.byId())
      .filter((s) => s.project_id === projectId)
      .sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id));
  }

  source(id: string): AlertSource | undefined {
    return this.byId()[id];
  }

  firing(id: string): Firing[] | undefined {
    return this.firingById()[id];
  }

  loaded(projectId: string): boolean {
    return !!this.loadedProjects()[projectId];
  }

  private put(s: AlertSource): void {
    this.byId.update((m) => ({ ...m, [s.id]: s }));
  }

  /** A source pushed by the hub (its poll moved on, or it changed). */
  apply(s: AlertSource): void {
    const prev = this.byId()[s.id];
    this.put(s);
    if (this.firingById()[s.id] && prev && (prev.firing !== s.firing || prev.last_poll_at !== s.last_poll_at)) {
      void this.loadDetail(s.id);
    }
  }

  async loadProject(projectId: string): Promise<void> {
    try {
      const { sources } = await this.api.list(projectId);
      this.byId.update((m) => {
        const next: Record<string, AlertSource> = {};
        for (const [id, s] of Object.entries(m)) if (s.project_id !== projectId) next[id] = s;
        for (const s of sources) next[s.id] = s;
        return next;
      });
      this.loadedProjects.update((m) => ({ ...m, [projectId]: true }));
      this.error.set('');
    } catch (err) {
      this.error.set(errorText(err, 'Could not load the alert sources'));
    }
  }

  /** Loads every project's sources (Ship). */
  async loadAll(): Promise<void> {
    try {
      const { sources } = await this.api.list();
      this.byId.update(() => Object.fromEntries(sources.map((s) => [s.id, s])));
      this.error.set('');
    } catch (err) {
      this.error.set(errorText(err, 'Could not load the alert sources'));
    }
  }

  async loadDetail(id: string): Promise<void> {
    try {
      const res = await this.api.get(id);
      this.put(res.source);
      this.firingById.update((m) => ({ ...m, [id]: res.firing }));
    } catch (err) {
      this.error.set(errorText(err, 'Could not load the alert source'));
    }
  }

  /** Makes a source; the error text (empty on success). */
  async create(input: SourceInput): Promise<string> {
    try {
      this.put(await this.api.create(input));
      this.error.set('');
      return '';
    } catch (err) {
      return errorText(err, 'Could not add the alert source');
    }
  }

  /** Changes a source; the error text (empty on success). */
  async update(id: string, input: SourceInput): Promise<string> {
    try {
      this.put(await this.api.update(id, input));
      this.error.set('');
      return '';
    } catch (err) {
      return errorText(err, 'Could not change the alert source');
    }
  }

  private setBusy(id: string, on: boolean): void {
    this.busy.update((b) => {
      const next = { ...b };
      if (on) next[id] = true;
      else delete next[id];
      return next;
    });
  }

  async delete(s: AlertSource): Promise<boolean> {
    this.setBusy(s.id, true);
    try {
      await this.api.delete(s.id);
      this.byId.update((m) => {
        const next = { ...m };
        delete next[s.id];
        return next;
      });
      this.error.set('');
      return true;
    } catch (err) {
      this.error.set(errorText(err, 'Could not delete the alert source'));
      return false;
    } finally {
      this.setBusy(s.id, false);
    }
  }

  /** Polls a source now; the poll's error text ('' when it worked). */
  async poll(s: AlertSource): Promise<string> {
    this.setBusy(s.id, true);
    try {
      const res = await this.api.poll(s.id);
      this.put(res.source);
      this.firingById.update((m) => ({ ...m, [s.id]: res.firing }));
      return '';
    } catch (err) {
      const src = err instanceof ApiError ? (err.details['source'] as AlertSource | undefined) : undefined;
      if (src?.id) this.put(src);
      return errorText(err, 'The poll failed');
    } finally {
      this.setBusy(s.id, false);
    }
  }
}
