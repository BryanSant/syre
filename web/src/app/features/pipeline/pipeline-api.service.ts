import { Injectable, inject } from '@angular/core';
import { ApiClientService } from '../../core/services/api-client.service';
import { PipelineRun, PipelineStepTail } from './pipeline.models';

/**
 * The pipeline domain's REST API (internal/pipeline/pipelinehttp): a project's runs, a
 * run at a ref or commit, one run, a step's output tail, cancel.
 */
@Injectable({ providedIn: 'root' })
export class PipelineApiService {
  private readonly api = inject(ApiClientService);

  /** A project's pipeline runs (one repo's when repo is set), newest first. */
  listRuns(projectId: string, repo?: string, limit?: number): Promise<PipelineRun[]> {
    const sp = new URLSearchParams();
    if (repo) sp.set('repo', repo);
    if (limit) sp.set('limit', String(limit));
    const qs = sp.toString();
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/pipeline-runs${qs ? '?' + qs : ''}`);
  }

  /** Runs a repo's pipeline at a ref or commit (neither: its default branch). */
  run(projectId: string, repoId: string, at: { ref?: string; sha?: string }): Promise<PipelineRun> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/repos/${encodeURIComponent(repoId)}/pipeline-runs`, {
      method: 'POST',
      body: JSON.stringify(at),
    });
  }

  getRun(id: string): Promise<PipelineRun> {
    return this.api.request(`/api/pipeline-runs/${encodeURIComponent(id)}`);
  }

  getStepTail(id: string, index: number): Promise<PipelineStepTail> {
    return this.api.request(`/api/pipeline-runs/${encodeURIComponent(id)}/steps/${index}/tail`);
  }

  cancelRun(id: string): Promise<PipelineRun> {
    return this.api.request(`/api/pipeline-runs/${encodeURIComponent(id)}/cancel`, { method: 'POST' });
  }
}
