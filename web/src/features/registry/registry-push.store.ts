import { writableSignal } from '../../core/state/orchestrator.store';
import { compareTimes } from '../../shared/time-order';
import type { RegistryApiService } from './registry-api.service';
import type { ImagePush, PushTarget } from './registry.models';

function errorText(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

/**
 * A project's push targets (where its pipeline images are published) and the pushes to them,
 * loaded by the view that shows them and kept live by fleet.update frames of kind
 * "registry_push" (an ImagePush).
 */
export class RegistryPushStore {
  private readonly targetsByProject = writableSignal<Record<string, PushTarget[]>>({});
  private readonly pushesById = writableSignal<Record<string, ImagePush>>({});
  readonly error = writableSignal('');
  readonly busy = writableSignal<Record<string, boolean>>({});

  constructor(private readonly api: RegistryApiService) {}

  targets(projectId: string): PushTarget[] {
    return this.targetsByProject()[projectId] ?? [];
  }

  /** A target's pushes, newest first. */
  pushes(targetId: string, limit = 5): ImagePush[] {
    return Object.values(this.pushesById())
      .filter((p) => p.target_id === targetId)
      .sort((a, b) => compareTimes(b.created_at, a.created_at) || b.id.localeCompare(a.id))
      .slice(0, limit);
  }

  apply(p: ImagePush): void {
    this.pushesById.update((m) => ({ ...m, [p.id]: p }));
  }

  async load(projectId: string): Promise<void> {
    try {
      const res = await this.api.pushTargets(projectId);
      this.targetsByProject.update((m) => ({ ...m, [projectId]: res.targets }));
      this.pushesById.update((m) => {
        const next: Record<string, ImagePush> = {};
        for (const [id, p] of Object.entries(m)) if (p.project_id !== projectId) next[id] = p;
        for (const p of res.pushes) next[p.id] = p;
        return next;
      });
      this.error.set('');
    } catch (err) {
      this.error.set(errorText(err, 'Could not load the push targets'));
    }
  }

  private async run(key: string, fn: () => Promise<void>, fallback: string): Promise<boolean> {
    this.busy.update((b) => ({ ...b, [key]: true }));
    try {
      await fn();
      this.error.set('');
      return true;
    } catch (err) {
      this.error.set(errorText(err, fallback));
      return false;
    } finally {
      this.busy.update((b) => {
        const next = { ...b };
        delete next[key];
        return next;
      });
    }
  }

  add(projectId: string, image: string, repository: string): Promise<boolean> {
    return this.run(
      'add',
      async () => {
        const t = await this.api.addPushTarget(projectId, image, repository);
        this.targetsByProject.update((m) => ({ ...m, [projectId]: [...(m[projectId] ?? []), t] }));
      },
      'Could not add the push target',
    );
  }

  remove(t: PushTarget): Promise<boolean> {
    return this.run(
      t.id,
      async () => {
        await this.api.deletePushTarget(t.id);
        this.targetsByProject.update((m) => ({ ...m, [t.project_id]: (m[t.project_id] ?? []).filter((x) => x.id !== t.id) }));
      },
      'Could not remove the push target',
    );
  }

  retry(p: ImagePush): Promise<boolean> {
    return this.run(p.id, async () => this.apply(await this.api.retryPush(p.id)), 'Could not retry the push');
  }
}
