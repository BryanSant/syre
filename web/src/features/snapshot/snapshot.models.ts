/**
 * Turn snapshots and the hub's shadow store (docs/design/snapshots.md): the TypeScript
 * mirror of internal/snapshot (view.go, restore.go, capture.go) and the gitutil diff types
 * it serves. Field names are the Go JSON tags; omitempty fields are optional.
 */

/** Where one turn's snapshots of one repo are (snapshot.State). */
export type SnapshotState = 'pending' | 'stored' | 'failed' | 'none';

/** What a diff compares (snapshot.DiffScope). */
export type DiffScope = 'merge_base' | 'last_commit' | 'last_turn' | 'turn_range' | 'commits';

/** How a file changed (gitutil.FileStatus). */
export type FileStatus = 'added' | 'modified' | 'deleted' | 'renamed' | 'copied' | 'type_changed';

/** Why a changed file is not in a snapshot (protocol.SnapshotSkipReason). */
export type SnapshotSkipReason = 'file_too_large' | 'turn_too_large';

/** Where a moved chat's checkout state came from (snapshot.StateSource). */
export type StateSource = 'capture' | 'turn';

export interface DiffStats {
  files_changed: number;
  insertions: number;
  deletions: number;
}

/** One changed file of a diff (gitutil.FileChange). */
export interface FileChange {
  path: string;
  old_path?: string;
  status: FileStatus;
  old_blob?: string;
  new_blob?: string;
  old_mode?: string;
  new_mode?: string;
  insertions: number;
  deletions: number;
  binary?: boolean;
}

export interface SnapshotSkip {
  path: string;
  size: number;
  reason: SnapshotSkipReason;
}

/** One turn's snapshots of one repo (snapshot.RepoView). */
export interface RepoSnapshot {
  id: string;
  chat_id: string;
  seq: number;
  turn_id: string;
  repo_id: string;
  repo: string;
  machine_id: string;
  state: SnapshotState;
  error?: string;
  base?: string;
  before?: string;
  before_head?: string;
  after?: string;
  after_head?: string;
  stats: DiffStats;
  files: FileChange[];
  skipped: SnapshotSkip[];
  created_at: string;
  stored_at?: string;
}

/** One turn: its repos' snapshots and their totals (snapshot.TurnView). */
export interface TurnSnapshots {
  seq: number;
  turn_id: string;
  created_at: string;
  stats: DiffStats;
  repos: RepoSnapshot[];
}

/** Where a forked chat came from (snapshot.ForkView). */
export interface ForkOrigin {
  from_chat_id: string;
  from_seq: number;
  native: boolean;
}

/** GET /api/chats/{chat}/snapshots (snapshot.ChatView). */
export interface ChatSnapshots {
  chat_id: string;
  chat_sid: string;
  fork?: ForkOrigin;
  latest_seq: number;
  turns: TurnSnapshots[];
}

/** GET /api/chats/{chat}/snapshots/diff (snapshot.DiffView). */
export interface SnapshotDiff {
  chat_id: string;
  repo_id: string;
  repo: string;
  scope: DiffScope;
  from: string;
  to: string;
  files: FileChange[];
  stats: DiffStats;
}

/** One side of a file: its text when it is text (capped at 1 MiB), else only its size. */
export interface FileSide {
  exists: boolean;
  blob?: string;
  size: number;
  binary: boolean;
  truncated: boolean;
  text?: string;
}

/** GET /api/chats/{chat}/snapshots/file (snapshot.FileView). */
export interface SnapshotFile {
  repo: string;
  path: string;
  old_path?: string;
  from: string;
  to: string;
  before: FileSide;
  after: FileSide;
}

/** A checkout restored on a machine (snapshot.RestoredRepo). */
export interface RestoredRepo {
  repo_id: string;
  repo: string;
  path: string;
  source?: string;
  reused?: boolean;
  stashed?: string;
}

/** POST /api/chats/{chat}/snapshots/fork, 201 (snapshot.ForkResult). */
export interface ForkResult {
  chat_id: string;
  chat_sid: string;
  machine_id: string;
  cwd: string;
  from_seq: number;
  native: boolean;
  repos: RestoredRepo[];
}

/** POST /api/chats/{chat}/snapshots/revert (snapshot.RevertResult). */
export interface RevertResult {
  chat_id: string;
  seq: number;
  repos: RestoredRepo[];
}

/** A repo's work as the shadow repo has it (snapshot.RepoState). */
export interface RepoState {
  repo_id: string;
  repo: string;
  commit: string;
  head: string;
  base?: string;
  branch?: string;
  source: StateSource;
  seq?: number;
  skipped?: SnapshotSkip[];
}

/** GET|PUT /api/snapshots/repos/{repo}/settings (snapshot.RepoSettings). */
export interface SnapshotRepoSettings {
  repo_id: string;
  direct: boolean;
}

/** A diff range of a chat's snapshots, as the query of /diff and /file takes it. */
export interface SnapshotRange {
  scope: DiffScope;
  repo?: string;
  from_seq?: number;
  to_seq?: number;
  from?: string;
  to?: string;
}
