import { writableSignal } from '../../core/state/orchestrator.store';
import type { MaintenanceApiService } from './maintenance-api.service';
import type {
  MaintenanceResult,
  MaintenanceUpdate,
  ScheduleChange,
  ScheduleRequest,
  ScheduleView,
} from './maintenance.models';

function errorText(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

/**
 * Maintenance schedules in the web app: every schedule a view loaded (with its latest
 * verdict), each one's recent results once its detail was opened, and the calls that
 * create, change, delete, run and file. Kept live by fleet.update frames of kind
 * "maintenance"; a schedule's frame after a run reloads its results when they are shown.
 */
export class MaintenanceStore {
  private readonly byId = writableSignal<Record<string, ScheduleView>>({});
  private readonly resultsById = writableSignal<Record<string, MaintenanceResult[]>>({});
  /** Projects whose schedules were loaded. */
  private readonly loadedProjects = writableSignal<Record<string, boolean>>({});
  readonly error = writableSignal('');
  /** Schedules a call is in flight for, by id. */
  readonly busy = writableSignal<Record<string, boolean>>({});

  constructor(private readonly api: MaintenanceApiService) {}

  /** A project's schedules, those tripped first, then by what they check. */
  schedulesFor(projectId: string): ScheduleView[] {
    const rank = (s: ScheduleView) => (s.verdict === 'fail' ? 0 : s.verdict === 'warn' ? 1 : s.verdict === 'error' ? 2 : 3);
    return Object.values(this.byId())
      .filter((s) => s.project_id === projectId)
      .sort((a, b) => rank(a) - rank(b) || a.what.localeCompare(b.what) || a.id.localeCompare(b.id));
  }

  schedule(id: string): ScheduleView | undefined {
    return this.byId()[id];
  }

  results(id: string): MaintenanceResult[] | undefined {
    return this.resultsById()[id];
  }

  loaded(projectId: string): boolean {
    return !!this.loadedProjects()[projectId];
  }

  private put(s: ScheduleView): void {
    this.byId.update((m) => ({ ...m, [s.id]: { ...m[s.id], ...s, recent: s.recent ?? m[s.id]?.recent } }));
    if (s.recent) this.resultsById.update((m) => ({ ...m, [s.id]: s.recent ?? [] }));
  }

  private drop(id: string): void {
    this.byId.update((m) => {
      const next = { ...m };
      delete next[id];
      return next;
    });
    this.resultsById.update((m) => {
      const next = { ...m };
      delete next[id];
      return next;
    });
  }

  async loadProject(projectId: string): Promise<void> {
    try {
      const list = await this.api.list({ project: projectId });
      this.byId.update((m) => {
        const next: Record<string, ScheduleView> = {};
        for (const [id, s] of Object.entries(m)) if (s.project_id !== projectId) next[id] = s;
        for (const s of list) next[s.id] = { ...s, recent: m[s.id]?.recent };
        return next;
      });
      this.loadedProjects.update((m) => ({ ...m, [projectId]: true }));
      this.error.set('');
    } catch (err) {
      this.error.set(errorText(err, 'Could not load the maintenance schedules'));
    }
  }

  /** Loads every project's schedules (Ship). */
  async loadAll(projectIds: readonly string[]): Promise<void> {
    try {
      const list = await this.api.list();
      this.byId.update((m) => {
        const next: Record<string, ScheduleView> = {};
        for (const s of list) next[s.id] = { ...s, recent: m[s.id]?.recent };
        return next;
      });
      this.loadedProjects.update((m) => {
        const next = { ...m };
        for (const id of projectIds) next[id] = true;
        return next;
      });
      this.error.set('');
    } catch (err) {
      this.error.set(errorText(err, 'Could not load the maintenance schedules'));
    }
  }

  /** Loads a schedule's recent results (its detail). */
  async loadResults(id: string): Promise<void> {
    try {
      const rs = await this.api.results(id, 20);
      this.resultsById.update((m) => ({ ...m, [id]: rs }));
    } catch (err) {
      this.error.set(errorText(err, 'Could not load the results'));
    }
  }

  /** A frame of kind "maintenance". */
  applyUpdate(u: MaintenanceUpdate): void {
    if (u.deleted) this.drop(u.deleted);
    if (u.schedule) {
      const prev = this.byId()[u.schedule.id];
      this.put(u.schedule);
      // A new result: the shown results follow.
      if (this.resultsById()[u.schedule.id] && prev?.last_run_at !== u.schedule.last_run_at) {
        void this.loadResults(u.schedule.id);
      }
    }
  }

  private async call(id: string, fn: () => Promise<ScheduleView | void>, fallback: string): Promise<boolean> {
    this.busy.update((b) => ({ ...b, [id]: true }));
    try {
      const res = await fn();
      if (res) this.put(res);
      this.error.set('');
      return true;
    } catch (err) {
      this.error.set(errorText(err, fallback));
      return false;
    } finally {
      this.busy.update((b) => {
        const next = { ...b };
        delete next[id];
        return next;
      });
    }
  }

  /** Makes a schedule; the error text (empty on success) for the form. */
  async create(req: ScheduleRequest): Promise<string> {
    try {
      this.put(await this.api.create(req));
      this.error.set('');
      return '';
    } catch (err) {
      return errorText(err, 'Could not make the schedule');
    }
  }

  /** Changes a schedule; the error text (empty on success) for the form. */
  async update(id: string, change: ScheduleChange): Promise<string> {
    try {
      this.put(await this.api.update(id, change));
      this.error.set('');
      return '';
    } catch (err) {
      return errorText(err, 'Could not change the schedule');
    }
  }

  setEnabled(s: ScheduleView, enabled: boolean): Promise<boolean> {
    return this.call(s.id, () => this.api.update(s.id, { enabled }), 'Could not change the schedule');
  }

  async delete(s: ScheduleView): Promise<boolean> {
    const ok = await this.call(s.id, () => this.api.delete(s.id), 'Could not delete the schedule');
    if (ok) this.drop(s.id);
    return ok;
  }

  runNow(s: ScheduleView): Promise<boolean> {
    return this.call(s.id, () => this.api.run(s.id), 'Could not run the check');
  }

  fileIssue(s: ScheduleView): Promise<boolean> {
    return this.call(s.id, () => this.api.file(s.id), 'Could not file the issue');
  }
}
