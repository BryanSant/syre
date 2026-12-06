import { Injectable, inject, signal } from '@angular/core';
import { PipelineRun, PipelineStepTail } from '../models/pipeline.models';
import { ApiClientService } from '../services/api-client.service';

/** Newest first, like the hub's list. */
function newestFirst(a: PipelineRun, b: PipelineRun): number {
  return b.created_at.localeCompare(a.created_at) || b.id.localeCompare(a.id);
}

/**
 * Pipeline runs at a commit (docs/design/factory.md): the runs a view loaded, kept live by
 * fleet.update frames of kind "pipeline_run" (each carries the run and its steps without
 * output tails; a step's tail is fetched when someone opens it).
 */
@Injectable({ providedIn: 'root' })
export class PipelineStore {
  private readonly api = inject(ApiClientService);

  private readonly byId = signal<Record<string, PipelineRun>>({});
  readonly error = signal('');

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
      const runs = await this.api.listPipelineRuns(projectId, repoId);
      this.byId.update((m) => {
        const next = { ...m };
        for (const r of runs) next[r.id] = { ...next[r.id], ...r };
        return next;
      });
      this.error.set('');
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Could not load pipeline runs');
    }
  }

  /** A run pushed by the hub or returned by a call. */
  apply(run: PipelineRun): void {
    this.byId.update((m) => ({ ...m, [run.id]: { ...m[run.id], ...run } }));
  }

  async start(projectId: string, repoId: string, at: { ref?: string; sha?: string }): Promise<PipelineRun> {
    const run = await this.api.runPipeline(projectId, repoId, at);
    this.apply(run);
    return run;
  }

  async cancel(id: string): Promise<void> {
    this.apply(await this.api.cancelPipelineRun(id));
  }

  async refresh(id: string): Promise<void> {
    this.apply(await this.api.getPipelineRun(id));
  }

  stepTail(id: string, index: number): Promise<PipelineStepTail> {
    return this.api.getPipelineStepTail(id, index);
  }
}
