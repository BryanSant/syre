/**
 * The review domain (docs/design/review.md): rounds, seen files, inline comments, Change
 * Guides and CI on the review. The TypeScript mirror of internal/review (review.go,
 * service.go, diff.go, ci.go). The delivery record a verdict writes stays in
 * core/models/review.models.ts.
 */
import type { DiffStats, FileChange, SnapshotFile } from '../snapshot/snapshot.models';
import type { Review } from '../../core/models/review.models';

/** What a review is about (review.SubjectKind). */
export type SubjectKind = 'issue' | 'task';
/** Who gave a round's verdict (review.ReviewerKind). */
export type ReviewerKind = 'person' | 'agent';
/** A round's outcome (review.Verdict). */
export type Verdict = 'pending' | 'approved' | 'changes_requested' | 'failed';
/** Where a Change Guide is (review.GuideState). */
export type GuideState = 'pending' | 'ready' | 'failed';
/** What asked for a guide (review.GuideSource). */
export type GuideSource = 'cross_review' | 'on_demand';
/** Where an inline comment is (review.CommentStatus). */
export type CommentStatus = 'open' | 'sent' | 'resolved' | 'outdated';
/** Which side of a diff a comment is on (review.Side). */
export type CommentSide = 'old' | 'new' | 'file';
/** What a review's diff compares (review.Scope). */
export type ReviewScope = 'merge_base' | 'last_commit' | 'last_turn' | 'turn_range' | 'since_verdict';
/** How requested changes reached the agent (review.ChangesVia). */
export type ChangesVia = 'turn' | 'steered' | 'follow_up';
/** A commit's CI, summarized (review.CIState). */
export type CIState = 'none' | 'pending' | 'passed' | 'failed';
/** A person's verdict as POST /api/tasks/{task}/review takes it. */
export type ReviewDecisionKind = Extract<Verdict, 'approved' | 'changes_requested'>;

export interface SubjectRepo {
  repo_id?: string;
  repo: string;
  branch?: string;
  base?: string;
}

export interface ReviewSubject {
  kind: SubjectKind;
  id: string;
  sid: string;
  title: string;
  project_id?: string;
  issue_id?: string;
  task_id?: string;
  chat_id?: string;
  machine_id?: string;
  acceptance?: string[];
  repos: SubjectRepo[];
}

export interface ReviewHead {
  repo_id: string;
  repo: string;
  commit: string;
  head?: string;
}

export interface CommentCounts {
  open: number;
  sent: number;
  resolved: number;
  outdated: number;
}

export interface ReviewRound {
  id: string;
  subject_kind: SubjectKind;
  subject_id: string;
  project_id?: string;
  issue_id?: string;
  task_id?: string;
  chat_id?: string;
  round: number;
  reviewer: ReviewerKind;
  reviewer_chat_id?: string;
  reviewer_agent?: string;
  decided_by?: string;
  verdict: Verdict;
  note?: string;
  heads: ReviewHead[];
  guide_id?: string;
  comments: number;
  created_at: string;
  decided_at?: string;
}

export interface GuideRef {
  repo: string;
  path: string;
  /** Lines of the change's end; 0 is the whole file. */
  start: number;
  end: number;
}

export interface GuideSection {
  title: string;
  rationale: string;
  refs: GuideRef[];
}

export interface GuideRange {
  repo_id: string;
  repo: string;
  from: string;
  to: string;
}

export interface ChangeGuide {
  id: string;
  subject_kind: SubjectKind;
  subject_id: string;
  project_id?: string;
  round: number;
  source: GuideSource;
  state: GuideState;
  reviewer_chat_id?: string;
  reviewer_agent?: string;
  ranges: GuideRange[];
  since_verdict: boolean;
  summary?: string;
  sections: GuideSection[];
  structured: boolean;
  error?: string;
  created_at: string;
  finished_at?: string;
}

export interface ReviewComment {
  id: string;
  sid: string;
  subject_kind: SubjectKind;
  subject_id: string;
  project_id?: string;
  repo_id: string;
  repo: string;
  path: string;
  side: CommentSide;
  line_start: number;
  line_end: number;
  commit: string;
  to: string;
  author: string;
  body: string;
  status: CommentStatus;
  sent_round?: number;
  created_at: string;
  updated_at: string;
}

export interface SeenFile {
  subject_kind: SubjectKind;
  subject_id: string;
  project_id?: string;
  reviewer: string;
  repo_id: string;
  path: string;
  blob: string;
  commit: string;
  at: string;
}

/** GET /api/tasks/{task}/review (review.View). */
export interface ReviewView {
  subject: ReviewSubject;
  rounds: ReviewRound[];
  next_round: number;
  pending?: ReviewRound;
  last_verdict?: ReviewRound;
  guide?: ChangeGuide;
  heads: ReviewHead[];
  comments: CommentCounts;
}

/** POST /api/tasks/{task}/review (review.DecisionView). */
export interface ReviewDecisionResult {
  round: ReviewRound;
  comments_sent: number;
  delivered?: ChangesVia;
  follow_up_task_id?: string;
  follow_up_task_sid?: string;
  review?: Review;
  prompt?: string;
}

/** A changed file with the person's seen state and its comments' counts (review.FileEntry). */
export interface ReviewFileEntry extends FileChange {
  seen: boolean;
  seen_commit?: string;
  comments: CommentCounts;
}

export interface ReviewRepoDiff {
  repo_id: string;
  repo: string;
  scope: ReviewScope;
  from: string;
  to: string;
  stats: DiffStats;
  files: ReviewFileEntry[];
  seen_files: number;
}

/** GET /api/tasks/{task}/review/diff (review.DiffView). */
export interface ReviewDiff {
  subject: ReviewSubject;
  repos: ReviewRepoDiff[];
}

/** GET /api/tasks/{task}/review/file (review.FileResult). */
export interface ReviewFileResult {
  file: SnapshotFile;
  seen?: SeenFile;
  comments: ReviewComment[];
}

export interface PipelineCI {
  run_id: string;
  run_sid: string;
  state: CIState;
  detail?: string;
}

export interface ExternalCI {
  state: CIState;
  summary?: string;
  url?: string;
}

export interface RepoCI {
  repo_id: string;
  repo: string;
  branch?: string;
  head: string;
  pipeline?: PipelineCI;
  external?: ExternalCI;
  error?: string;
}

/** GET /api/tasks/{task}/review/ci (review.CIView). */
export interface ReviewCI {
  repos: RepoCI[];
}

/** The range of a review's diff, as /diff, /file and /seen/all take it. */
export interface ReviewRange {
  scope: ReviewScope;
  repo?: string;
  from_seq?: number;
  to_seq?: number;
}

/** POST /api/tasks/{task}/review/comments. */
export interface NewReviewComment {
  repo: string;
  path: string;
  side: CommentSide;
  line_start: number;
  line_end: number;
  commit: string;
  to: string;
  body: string;
}
