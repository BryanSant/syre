import { writableSignal } from '../../core/state/orchestrator.store';
import type { PipelineApiService } from './pipeline-api.service';
import type { PipelineRun, PipelineStepTail } from './pipeline.models';
import { compareTimes } from '../../shared/time-order';
import { errorText } from '../../shared/error-text';

/** Newest first, like the hub's list. */
function newestFirst(a: PipelineRun, b: PipelineRun): number {
  return compareTimes(b.created_at, a.created_at) || b.id.localeCompare(a.id);
}

/** Merges an incoming run snapshot without letting an older response overwrite a newer WS update. */
function mergeRun(prev: PipelineRun | undefined, incoming: PipelineRun): PipelineRun {
  if (prev && prev.updated_at && incoming.updated_at && compareTimes(incoming.updated_at, prev.updated_at) < 0) {
    return prev;
  }
  return { ...prev, ...incoming };
}

/**
 * Pipeline runs at a commit (docs/design/factory.md): the runs a view loaded, kept live by
 * fleet.update frames of kind "pipeline_run" (each carries the run and its steps without
 * output tails; a step's tail is fetched when someone opens it).
 */
export class PipelineStore {
  private readonly byId = writableSignal<Record<string, PipelineRun>>({});
  readonly error = writableSignal('');

  constructor(private readonly api: PipelineApiService) {}

  /** A project's runs (one repo's when repoId is set) that the store holds, newest first. */
  runsFor(projectId: string, repoId?: string): PipelineRun[] {
    return Object.values(this.byId())
      .filter((r) => r.project_id === projectId && (!repoId || r.repo_id === repoId))
      .sort(newestFirst);
  }

  run(id: string): PipelineRun | undefined {
    return this.byId()[id];
  }

  /** Loads a project's (or one repo's) recent runs. */
  async load(projectId: string, repoId?: string): Promise<void> {
    try {
      const runs = await this.api.listRuns(projectId, repoId);
      this.byId.update((m) => {
        const next = { ...m };
        for (const r of runs) next[r.id] = mergeRun(next[r.id], r);
        return next;
      });
      this.error.set('');
    } catch (err) {
      this.error.set(errorText(err, 'Could not load pipeline runs'));
    }
  }

  /** A run pushed by the hub or returned by a call. */
  apply(run: PipelineRun): void {
    this.byId.update((m) => ({ ...m, [run.id]: mergeRun(m[run.id], run) }));
  }

  async start(projectId: string, repoId: string, at: { ref?: string; sha?: string }): Promise<PipelineRun> {
    const run = await this.api.run(projectId, repoId, at);
    this.apply(run);
    return run;
  }

  async cancel(id: string): Promise<void> {
    this.apply(await this.api.cancelRun(id));
  }

  async refresh(id: string): Promise<void> {
    this.apply(await this.api.getRun(id));
  }

  stepTail(id: string, index: number): Promise<PipelineStepTail> {
    return this.api.getStepTail(id, index);
  }
}
