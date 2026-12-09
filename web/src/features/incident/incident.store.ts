import { writableSignal } from '../../core/state/orchestrator.store';
import type { IncidentApiService } from './incident-api.service';
import type { Incident, IncidentView } from './incident.models';
import { compareTimes } from '../../shared/time-order';

/** Newest opened first, like the hub's list. */
function newestOpened(a: IncidentView, b: IncidentView): number {
  return compareTimes(b.opened_at, a.opened_at) || b.id.localeCompare(a.id);
}

/**
 * The open incidents a view loaded, kept live by fleet.update frames of kind "incident"
 * (merged by id; one that resolves leaves the store).
 */
export class IncidentStore {
  private readonly byId = writableSignal<Record<string, IncidentView>>({});
  readonly error = writableSignal('');
  /** Incidents a call is in flight for, by id. */
  readonly busy = writableSignal<Record<string, boolean>>({});

  /** Orders loads and pushes: an incident pushed after a load started is newer than its answer. */
  private clock = 0;
  private readonly pushedAt = new Map<string, number>();

  constructor(private readonly api: IncidentApiService) {}

  /** A project's open incidents, newest opened first. */
  openFor(projectId: string): IncidentView[] {
    return Object.values(this.byId())
      .filter((i) => i.project_id === projectId && i.state === 'open')
      .sort(newestOpened);
  }

  incident(id: string): IncidentView | undefined {
    return this.byId()[id];
  }

  /** Loads a project's open incidents, replacing those the store held for it. */
  async loadOpen(projectId: string): Promise<void> {
    const started = ++this.clock;
    try {
      const list = await this.api.list({ project: projectId, state: 'open' });
      // A push that arrived while the list was in flight is newer than it: keep it (and
      // keep a resolved one gone).
      const pushedSince = (id: string) => (this.pushedAt.get(id) ?? 0) > started;
      this.byId.update((m) => {
        const next: Record<string, IncidentView> = {};
        for (const [id, i] of Object.entries(m)) if (i.project_id !== projectId || pushedSince(id)) next[id] = i;
        for (const i of list) if (!pushedSince(i.id)) next[i.id] = i;
        return next;
      });
      this.error.set('');
    } catch (err) {
      this.error.set(err instanceof Error && err.message ? err.message : 'Could not load incidents');
    }
  }

  /**
   * An incident pushed by the hub (without the project's name) or returned by a call:
   * merged into what the store holds; a resolved one leaves it.
   */
  apply(inc: Incident | IncidentView): void {
    this.pushedAt.set(inc.id, ++this.clock);
    this.byId.update((m) => {
      const next = { ...m };
      if (inc.state === 'resolved') delete next[inc.id];
      else next[inc.id] = { ...m[inc.id], ...inc, project: ('project' in inc ? inc.project : m[inc.id]?.project) ?? '' };
      return next;
    });
  }

  /** Files a capped incident's issue now; false (error set) on failure. */
  async fileIssue(id: string): Promise<boolean> {
    this.busy.update((b) => ({ ...b, [id]: true }));
    try {
      this.apply(await this.api.fileIssue(id));
      this.error.set('');
      return true;
    } catch (err) {
      this.error.set(err instanceof Error && err.message ? err.message : 'Could not file the issue');
      return false;
    } finally {
      this.busy.update((b) => {
        const next = { ...b };
        delete next[id];
        return next;
      });
    }
  }
}
