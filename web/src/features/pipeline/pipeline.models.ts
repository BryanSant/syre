import { shortSha } from '../../shared/digest';
/**
 * Pipeline runs at a commit (docs/design/factory.md, "Pipeline runs"): one run of a
 * repo's pipeline at one commit on one machine, pushed to every client as fleet.update
 * kind "pipeline_run" (steps without their output tails). Mirrors internal/pipeline
 * (Run, Step, Artifact, RunView) and pipelinehttp (StepTail).
 */

export type PipelineRunState = 'queued' | 'running' | 'passed' | 'failed' | 'canceled' | 'error' | 'skipped';
export type PipelineStepState = 'pending' | 'running' | 'passed' | 'failed' | 'skipped';

export interface PipelineStep {
  run_id: string;
  index: number;
  name: string;
  run?: string;
  release?: boolean;
  state: PipelineStepState;
  exit?: number;
  duration_ms?: number;
  started_at?: string;
  finished_at?: string;
  /** The step's output tail; list views leave it out (GET .../steps/{index}/tail serves it). */
  output_tail?: string;
}

/**
 * A file a passed run's step declared, stored as a blob in the hub's blob store
 * (docs/design/factory.md, "Blobs and artifacts"; internal/store/artifact.go).
 */
export interface PipelineArtifact {
  id: string;
  run_id: string;
  project_id: string;
  repo_id: string;
  /** The commit the run built. */
  sha: string;
  step: string;
  /** The file's name: what a deploy file names. */
  name: string;
  /** Its path in the repo. */
  path: string;
  /** "sha256:<hex>": GET /api/blobs/{digest} serves it. */
  digest: string;
  size: number;
  created_at: string;
}

/** What queued a run (Trigger* in Go): a merge into the default branch, a person, or a push to it. */
export type PipelineTrigger = 'merge' | 'manual' | 'push';

/** How a run's trigger reads. */
export function pipelineTriggerLabel(trigger: PipelineTrigger): string {
  switch (trigger) {
    case 'merge':
      return 'After a merge';
    case 'manual':
      return 'Started by hand';
    case 'push':
      return 'After a push';
  }
}

export interface PipelineRun {
  id: string;
  sid: string;
  project_id: string;
  repo_id: string;
  /** The repo's name and the machine's (the hub fills them in). */
  repo: string;
  machine?: string;
  ref?: string;
  sha?: string;
  trigger: PipelineTrigger;
  task_id?: string;
  worker_id?: string;
  state: PipelineRunState;
  error?: string;
  refusals?: number;
  /** A failed run's digest as the Orchestrator reads it (at most 250 tokens). */
  digest_text?: string;
  created_at: string;
  started_at?: string;
  finished_at?: string;
  updated_at: string;
  steps?: PipelineStep[];
  /** A passed run's artifacts, by name. */
  artifacts?: PipelineArtifact[];
}

export interface PipelineStepTail {
  run_id: string;
  index: number;
  name: string;
  state: PipelineStepState;
  tail: string;
}

/** A run that has not ended yet. */
export function pipelineRunLive(r: PipelineRun): boolean {
  return r.state === 'queued' || r.state === 'running';
}

/** "main@1a2b3c4d5e6f": the ref and the commit, either of which may be missing. */
export function pipelineAt(r: Pick<PipelineRun, 'ref' | 'sha'>): string {
  const sha = shortSha(r.sha);
  if (r.ref && sha) return `${r.ref}@${sha}`;
  return sha || r.ref || '';
}

/** The run's failing step, if any. */
export function pipelineFailingStep(r: PipelineRun): PipelineStep | undefined {
  return r.steps?.find((s) => s.state === 'failed');
}

/** How long a run took (or has been running), in ms. */
export function pipelineRunDuration(r: PipelineRun, now = Date.now()): number {
  if (!r.started_at) return 0;
  const end = r.finished_at ? Date.parse(r.finished_at) : now;
  return Math.max(0, end - Date.parse(r.started_at));
}

/** Where an artifact downloads from: its blob, saved under the artifact's name. */
export function artifactDownloadUrl(a: Pick<PipelineArtifact, 'digest' | 'name'>): string {
  const query = new URLSearchParams({ name: a.name });
  return `/api/blobs/${a.digest}?${query}`;
}

