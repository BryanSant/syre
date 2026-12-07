/**
 * The epic consolidator (docs/design/epic-consolidator.md): the TypeScript mirror of
 * internal/epic (epic.go, service.go View).
 */

/** One child's work of one repo going into the integration branch (epic.MergeState). */
export type EpicMergeState = 'pending' | 'merged' | 'conflict' | 'resolved' | 'failed';
/** Where merging a new head of the default branch into the integration branch is (epic.SyncState). */
export type EpicSyncState = 'pending' | 'merged' | 'conflict' | 'resolved' | 'failed' | 'superseded';
/** Where an epic's final gate and delivery are (epic.FinalState). */
export type FinalState = 'gating' | 'gate_failed' | 'review';

export interface EpicBranch {
  epic_id: string;
  epic_sid: string;
  project_id?: string;
  repo_id: string;
  repo: string;
  name: string;
  base: string;
  tip: string;
  updated_at: string;
}

export interface EpicMerge {
  id: string;
  epic_id: string;
  project_id?: string;
  issue_id: string;
  issue_sid: string;
  repo_id: string;
  repo: string;
  state: EpicMergeState;
  head?: string;
  commit?: string;
  /** A conflict's files. */
  files?: string[];
  /** The issue resolving the conflict (its id or sid). */
  resolution?: string;
  error?: string;
  created_at: string;
  updated_at: string;
}

/** A new head of a repo's default branch going into the integration branch (epic.Sync). */
export interface EpicSync {
  id: string;
  epic_id: string;
  project_id?: string;
  repo_id: string;
  repo: string;
  /** The default branch, and its new head. */
  branch: string;
  head: string;
  state: EpicSyncState;
  /** The integration branch's tip after the merge. */
  commit?: string;
  /** A conflict's files. */
  files?: string[];
  /** The issue resolving the conflict (its id). */
  resolution?: string;
  error?: string;
  created_at: string;
  updated_at: string;
}

export interface EpicFinal {
  epic_id: string;
  project_id?: string;
  state: FinalState;
  machine_id?: string;
  task_id?: string;
  failed_step?: string;
  output?: string;
  error?: string;
  updated_at: string;
}

export interface EpicChild {
  issue_id: string;
  sid: string;
  ref: string;
  title: string;
  status: string;
}

/** GET /api/epics/{epic}/integration (epic.View). */
export interface EpicIntegration {
  epic_id: string;
  epic_sid: string;
  branch: string;
  repos: EpicBranch[];
  merges: EpicMerge[];
  /** The default branch's heads merged in, oldest first. */
  syncs: EpicSync[];
  children: EpicChild[];
  final?: EpicFinal;
}
