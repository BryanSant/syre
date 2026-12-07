import { createMemo, type Accessor } from 'solid-js';
import { writableSignal } from '../../core/state/orchestrator.store';
import type { DeployApiService, EnvironmentInput } from './deploy-api.service';
import type { DeployView, Environment, Release } from './deploy.models';
import { compareTimes } from '../../shared/time-order';

function errorText(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

/** Promotion order, like the hub's list. */
function byPosition(a: Environment, b: Environment): number {
  return a.position - b.position || a.name.localeCompare(b.name);
}

/**
 * Deploys in the web app: the deploys waiting for a person's approval (each one a card in
 * Decisions, on the desktop and the phone), the recent deploys and environments a view
 * loaded, kept live by fleet.update frames of kind "deploy" and "environment", and the
 * releases a view fetched.
 */
export class DeployStore {
  private readonly deploysById = writableSignal<Record<string, DeployView>>({});
  private readonly envsById = writableSignal<Record<string, Environment>>({});
  private readonly releasesById = writableSignal<Record<string, Release>>({});
  private readonly releaseFetches = new Set<string>();
  readonly error = writableSignal('');
  /** Deploys a call is in flight for, by id. */
  readonly busy = writableSignal<Record<string, boolean>>({});

  /** Deploys waiting for a person's approval, oldest first. */
  readonly awaiting: Accessor<DeployView[]>;

  constructor(private readonly api: DeployApiService) {
    this.awaiting = createMemo(() =>
      Object.values(this.deploysById())
        .filter((d) => d.state === 'awaiting_approval')
        .sort((a, b) => compareTimes(a.created_at, b.created_at) || a.id.localeCompare(b.id)),
    );
  }

  deploy(id: string): DeployView | undefined {
    return this.deploysById()[id];
  }

  /** A project's most recent deploys the store holds, newest first. */
  deploysFor(projectId: string, limit: number): DeployView[] {
    return Object.values(this.deploysById())
      .filter((d) => d.project_id === projectId)
      .sort((a, b) => compareTimes(b.created_at, a.created_at) || b.id.localeCompare(a.id))
      .slice(0, limit);
  }

  /** Loads a project's most recent deploys (they stay live through fleet.update). */
  async loadDeploys(projectId: string, limit: number): Promise<void> {
    try {
      const list = await this.api.listDeploys({ project: projectId, limit });
      this.deploysById.update((m) => {
        const next = { ...m };
        for (const d of list) next[d.id] = d;
        return next;
      });
    } catch (err) {
      this.error.set(errorText(err, 'Could not load deploys'));
    }
  }

  /** A release the store fetched (releases never change). */
  release(id: string): Release | undefined {
    return this.releasesById()[id];
  }

  /** Fetches a release once, unless the store has it or a fetch is in flight. */
  async ensureRelease(id: string): Promise<void> {
    if (!id || this.releasesById()[id] || this.releaseFetches.has(id)) return;
    this.releaseFetches.add(id);
    try {
      const r = await this.api.getRelease(id);
      this.releasesById.update((m) => ({ ...m, [r.id]: r }));
    } catch {
      // the environment still shows the release's sid; a later look fetches it again
    } finally {
      this.releaseFetches.delete(id);
    }
  }

  /** A project's environments the store holds, in promotion order. */
  environmentsFor(projectId: string): Environment[] {
    return Object.values(this.envsById())
      .filter((e) => e.project_id === projectId)
      .sort(byPosition);
  }

  /** Loads the deploys waiting for approval (on every connect). */
  async loadAwaiting(): Promise<void> {
    try {
      const list = await this.api.listDeploys({ state: 'awaiting_approval', limit: 100 });
      this.deploysById.update((m) => {
        const next: Record<string, DeployView> = {};
        for (const [id, d] of Object.entries(m)) if (d.state !== 'awaiting_approval') next[id] = d;
        for (const d of list) next[d.id] = d;
        return next;
      });
    } catch {
      // transient: keep what is shown
    }
  }

  /** A deploy pushed by the hub or returned by a call. */
  applyDeploy(d: DeployView): void {
    this.deploysById.update((m) => ({ ...m, [d.id]: d }));
  }

  /** An environment pushed by the hub (or its deletion) or returned by a call. */
  applyEnvironment(e: Environment): void {
    this.envsById.update((m) => {
      const next = { ...m };
      if (e.deleted) delete next[e.id];
      else next[e.id] = e;
      return next;
    });
  }

  async loadEnvironments(projectId: string): Promise<void> {
    try {
      const list = await this.api.listEnvironments(projectId);
      this.envsById.update((m) => {
        const next: Record<string, Environment> = {};
        for (const [id, e] of Object.entries(m)) if (e.project_id !== projectId) next[id] = e;
        for (const e of list) next[e.id] = e;
        return next;
      });
      this.error.set('');
    } catch (err) {
      this.error.set(errorText(err, 'Could not load environments'));
    }
  }

  /** Runs a change and applies the environment it returns; false (error set) on failure. */
  private async change(fn: () => Promise<Environment>, fallback: string): Promise<boolean> {
    try {
      this.applyEnvironment(await fn());
      this.error.set('');
      return true;
    } catch (err) {
      this.error.set(errorText(err, fallback));
      return false;
    }
  }

  createEnvironment(projectId: string, input: EnvironmentInput): Promise<boolean> {
    return this.change(() => this.api.createEnvironment(projectId, input), 'Could not add the environment');
  }

  updateEnvironment(id: string, input: EnvironmentInput): Promise<boolean> {
    return this.change(() => this.api.updateEnvironment(id, input), 'Could not change the environment');
  }

  addTarget(id: string, machine: string): Promise<boolean> {
    return this.change(() => this.api.addTarget(id, machine), 'Could not add the machine');
  }

  removeTarget(id: string, machine: string): Promise<boolean> {
    return this.change(() => this.api.removeTarget(id, machine), 'Could not remove the machine');
  }

  async deleteEnvironment(e: Environment): Promise<boolean> {
    try {
      await this.api.deleteEnvironment(e.id);
      this.applyEnvironment({ ...e, deleted: true });
      this.error.set('');
      return true;
    } catch (err) {
      this.error.set(errorText(err, 'Could not delete the environment'));
      return false;
    }
  }

  /** Sets and removes keys of a secret set; the values never come back. */
  async putSecretSet(e: Environment, name: string, values: Record<string, string>, remove: string[] = []): Promise<boolean> {
    try {
      await this.api.putSecretSet(e.id, name, values, remove);
      await this.loadEnvironments(e.project_id);
      return true;
    } catch (err) {
      this.error.set(errorText(err, 'Could not save the secret set'));
      return false;
    }
  }

  async deleteSecretSet(e: Environment, name: string): Promise<boolean> {
    try {
      await this.api.deleteSecretSet(e.id, name);
      await this.loadEnvironments(e.project_id);
      return true;
    } catch (err) {
      this.error.set(errorText(err, 'Could not delete the secret set'));
      return false;
    }
  }

  /** Approves or denies a deploy awaiting approval; false (error set) on failure. */
  async decide(d: DeployView, decision: 'approve' | 'deny', note?: string): Promise<boolean> {
    this.busy.update((b) => ({ ...b, [d.id]: true }));
    try {
      const res = decision === 'approve' ? await this.api.approve(d.id) : await this.api.deny(d.id, note);
      this.applyDeploy(res);
      this.error.set('');
      return true;
    } catch (err) {
      this.error.set(errorText(err, decision === 'approve' ? 'Could not approve the deploy' : 'Could not deny the deploy'));
      return false;
    } finally {
      this.busy.update((b) => {
        const next = { ...b };
        delete next[d.id];
        return next;
      });
    }
  }
}
