import { writableSignal } from '../../core/state/orchestrator.store';
import type { DeployApiService, ReleaseGates } from './deploy-api.service';
import type { Head, ReleaseGate } from './deploy.models';

function errorText(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

/**
 * Release gates (docs/design/factory.md, "External CI and the release gate"): whether each
 * repo's releases also wait for its external CI, and each repo's head (the newest
 * default-branch commit the gate looks at, with its external CI). Loaded per project by the
 * views that show them, kept live by fleet.update frames of kind "deploy_head".
 */
export class ReleaseGateStore {
  private readonly byProject = writableSignal<Record<string, ReleaseGates>>({});
  private readonly loads = new Map<string, Promise<void>>();
  /** Projects fetched once (plain: callers ask from effects, which must not read signals). */
  private readonly fetched = new Set<string>();
  readonly error = writableSignal('');
  /** Repos a change is in flight for, by repo id. */
  readonly busy = writableSignal<Record<string, boolean>>({});

  constructor(private readonly api: DeployApiService) {}

  loaded(projectId: string): boolean {
    return !!this.byProject()[projectId];
  }

  gate(projectId: string, repoId: string): ReleaseGate | undefined {
    return this.byProject()[projectId]?.gates.find((g) => g.repo_id === repoId);
  }

  head(projectId: string, repoId: string): Head | undefined {
    return this.byProject()[projectId]?.heads.find((h) => h.repo_id === repoId);
  }

  heads(projectId: string): Head[] {
    return this.byProject()[projectId]?.heads ?? [];
  }

  /** Loads a project's gates and heads once (again with force). */
  load(projectId: string, force = false): Promise<void> {
    if (!projectId || (!force && this.fetched.has(projectId))) return Promise.resolve();
    const inflight = this.loads.get(projectId);
    if (inflight) return inflight;
    const p = (async () => {
      try {
        const res = await this.api.releaseGates(projectId);
        this.fetched.add(projectId);
        this.byProject.update((m) => ({ ...m, [projectId]: res }));
        this.error.set('');
      } catch (err) {
        this.error.set(errorText(err, 'Could not load the release gates'));
      } finally {
        this.loads.delete(projectId);
      }
    })();
    this.loads.set(projectId, p);
    return p;
  }

  /** Sets a repo's gate; false (error set) on failure. */
  async set(projectId: string, repoId: string, externalChecks: boolean): Promise<boolean> {
    this.busy.update((b) => ({ ...b, [repoId]: true }));
    try {
      const g = await this.api.setReleaseGate(projectId, repoId, externalChecks);
      this.byProject.update((m) => {
        const cur = m[projectId] ?? { gates: [], heads: [] };
        return { ...m, [projectId]: { ...cur, gates: [...cur.gates.filter((x) => x.repo_id !== g.repo_id), g] } };
      });
      this.error.set('');
      return true;
    } catch (err) {
      this.error.set(errorText(err, 'Could not change the release gate'));
      return false;
    } finally {
      this.busy.update((b) => {
        const next = { ...b };
        delete next[repoId];
        return next;
      });
    }
  }

  /** A head pushed by the hub (its external CI moved on). */
  applyHead(h: Head): void {
    this.byProject.update((m) => {
      const cur = m[h.project_id];
      if (!cur) return m;
      return { ...m, [h.project_id]: { ...cur, heads: [...cur.heads.filter((x) => x.repo_id !== h.repo_id), h] } };
    });
  }
}
