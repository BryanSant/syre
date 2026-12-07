/**
 * Agent Blame (docs/design/provenance.md): the TypeScript mirror of internal/provenance
 * (provenance.go, blame.go). Field names are the Go JSON tags.
 */

/** How a lookup knows who wrote a line (provenance.Confidence). */
export type Confidence = 'exact' | 'trailer' | 'fingerprint' | 'none';
/** Where the recording of a landed merge is (provenance.MergeState). */
export type ProvenanceMergeState = 'pending' | 'recorded' | 'failed';
/** What a recorded merge's hunks were computed from (provenance.Source). */
export type ProvenanceSource = 'commit' | 'snapshots' | 'none';

export interface PinnedDecision {
  id: string;
  author: string;
  body: string;
  at: string;
}

export interface ProvenanceMerge {
  id: string;
  repo_id: string;
  project_id?: string;
  commit?: string;
  branch?: string;
  issue_id?: string;
  issue_sid?: string;
  issue_title?: string;
  task_id?: string;
  task_sid?: string;
  chat_id?: string;
  chat_sid?: string;
  agent?: string;
  model?: string;
  summary?: string;
  decisions: PinnedDecision[];
  state: ProvenanceMergeState;
  source?: ProvenanceSource;
  from?: string;
  to?: string;
  error?: string;
  merged_at: string;
  recorded_at?: string;
}

export interface ProvenanceHunk {
  id: number;
  merge_id: string;
  path: string;
  start: number;
  count: number;
  chat_id?: string;
  chat_sid?: string;
  seq?: number;
  turn_id?: string;
  agent?: string;
  model?: string;
  prompt?: string;
  hash: string;
}

export interface MatchView {
  context: number;
  of: number;
}

/** GET /api/provenance/repos/{repo}/blame (provenance.LineBlame). */
export interface LineBlame {
  repo_id: string;
  repo: string;
  path: string;
  line: number;
  commit?: string;
  text?: string;
  origin?: string;
  origin_line?: number;
  origin_path?: string;
  confidence: Confidence;
  match?: MatchView;
  note?: string;
  merge?: ProvenanceMerge;
  hunk?: ProvenanceHunk;
}

/** Lines with the same attribution (provenance.Range); 1-based, end inclusive. */
export interface BlameRange {
  start: number;
  end: number;
  confidence: Confidence;
  merge: string;
  chat_id?: string;
  chat_sid?: string;
  seq?: number;
  turn_id?: string;
  origin?: string;
}

/** GET /api/provenance/repos/{repo}/blame-file (provenance.FileBlame). */
export interface FileBlame {
  repo_id: string;
  repo: string;
  path: string;
  commit: string;
  lines: number;
  ranges: BlameRange[];
  merges: Record<string, ProvenanceMerge>;
}

/** GET|PUT /api/provenance/repos/{repo}/settings (provenance.RepoSettings). */
export interface ProvenanceRepoSettings {
  repo_id: string;
  trailers: boolean;
}
