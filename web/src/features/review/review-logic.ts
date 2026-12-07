/**
 * Pure review drawer logic: scopes, seen stepping and progress, where comments hang, what
 * a guide's ref points at, and the verdict bar's words.
 */
import type {
  CIState,
  CommentCounts,
  CommentSide,
  GuideRef,
  ReviewComment,
  ReviewRepoDiff,
  ReviewScope,
  Verdict,
} from './review.models';

export interface ScopeOption {
  value: ReviewScope;
  label: string;
}

/** The review's scopes; "since last verdict" only once there is one. */
export function scopeOptions(hasVerdict: boolean): ScopeOption[] {
  const out: ScopeOption[] = [
    { value: 'merge_base', label: 'Whole change' },
    { value: 'last_commit', label: 'Uncommitted' },
    { value: 'last_turn', label: 'Last turn' },
    { value: 'turn_range', label: 'Since turn…' },
  ];
  if (hasVerdict) out.push({ value: 'since_verdict', label: 'Since last verdict' });
  return out;
}

/**
 * The next file not seen, from `from` in direction `dir`, wrapping round; -1 when every
 * file is seen.
 */
export function nextUnseen(files: readonly { seen?: boolean }[], from: number, dir: 1 | -1): number {
  const n = files.length;
  for (let step = 1; step <= n; step++) {
    const i = (((from + dir * step) % n) + n) % n;
    if (!files[i].seen) return i;
  }
  return -1;
}

/** Seen files of every repo of the diff. */
export function seenProgress(repos: readonly ReviewRepoDiff[]): { seen: number; total: number } {
  return repos.reduce((acc, r) => ({ seen: acc.seen + r.seen_files, total: acc.total + r.files.length }), { seen: 0, total: 0 });
}

/** A file entry marked seen or not, with its repo's count kept right. Pure. */
export function withSeen(repo: ReviewRepoDiff, path: string, seen: boolean, commit: string): ReviewRepoDiff {
  let delta = 0;
  const files = repo.files.map((f) => {
    if (f.path !== path || f.seen === seen) return f;
    delta += seen ? 1 : -1;
    return { ...f, seen, seen_commit: seen ? commit : f.seen_commit };
  });
  return { ...repo, files, seen_files: repo.seen_files + delta };
}

/** The commit a new comment on a side is anchored to: the diff's start for old lines, else its end. */
export function commentCommit(side: CommentSide, range: { from: string; to: string }): string {
  return side === 'old' ? range.from : range.to;
}

/** A file's comments, split by where they show. */
export interface FileComments {
  /** Anchored to a line of this diff: key `old:<line_end>` / `new:<line_end>`. */
  lines: Map<string, ReviewComment[]>;
  /** On the whole file (side file) at this diff's end. */
  file: ReviewComment[];
  /** Written on another version of the file (sent, outdated, or older): shown with their round. */
  elsewhere: ReviewComment[];
}

/**
 * Groups one file's comments for the diff `range`: a comment shows at its line when its
 * commit is this diff's commit of its side; otherwise in the file's list of comments on
 * other versions. Oldest first in each group.
 */
export function fileComments(comments: readonly ReviewComment[], path: string, range: { from: string; to: string }, oldPath?: string): FileComments {
  const out: FileComments = { lines: new Map(), file: [], elsewhere: [] };
  const mine = comments
    .filter((c) => c.path === path || (!!oldPath && c.path === oldPath))
    .slice()
    .sort((a, b) => a.created_at.localeCompare(b.created_at) || a.id.localeCompare(b.id));
  for (const c of mine) {
    const here = c.commit === commentCommit(c.side, range);
    if (!here) {
      out.elsewhere.push(c);
    } else if (c.side === 'file') {
      out.file.push(c);
    } else {
      const key = `${c.side}:${c.line_end}`;
      const list = out.lines.get(key);
      if (list) list.push(c);
      else out.lines.set(key, [c]);
    }
  }
  return out;
}

/** A comment with its count added to a counts record (open, sent, ...). */
export function countComments(comments: readonly ReviewComment[]): CommentCounts {
  const c: CommentCounts = { open: 0, sent: 0, resolved: 0, outdated: 0 };
  for (const x of comments) c[x.status]++;
  return c;
}

/** Replaces or adds a comment in a list (a live update or an edit's answer). Pure. */
export function upsertComment(list: readonly ReviewComment[], c: ReviewComment): ReviewComment[] {
  const i = list.findIndex((x) => x.id === c.id);
  if (i < 0) return [...list, c];
  const out = list.slice();
  out[i] = c;
  return out;
}

/** Where a guide's ref points: the repo and file of the diff, and the first line (0: the file). */
export interface GuideTarget {
  repo: number;
  file: number;
  line: number;
}

export function guideTarget(ref: GuideRef, repos: readonly ReviewRepoDiff[]): GuideTarget | null {
  const ri = repos.findIndex((r) => r.repo === ref.repo || r.repo_id === ref.repo);
  const candidates = ri >= 0 ? [ri] : repos.length === 1 ? [0] : [];
  for (const r of candidates) {
    const fi = repos[r].files.findIndex((f) => f.path === ref.path || f.old_path === ref.path);
    if (fi >= 0) return { repo: r, file: fi, line: Math.max(0, ref.start) };
  }
  return null;
}

/** "lines 3–5", "line 3", "the whole file". */
export function linesLabel(start: number, end: number): string {
  if (start <= 0) return 'the whole file';
  return end > start ? `lines ${start}–${end}` : `line ${start}`;
}

/** Request changes needs an open comment or a note. */
export function canRequestChanges(open: number, note: string): boolean {
  return open > 0 || note.trim().length > 0;
}

export function requestChangesLabel(open: number): string {
  return open > 0 ? `Request changes (${open})` : 'Request changes';
}

export function verdictLabel(v: Verdict): string {
  switch (v) {
    case 'pending':
      return 'Reviewing';
    case 'approved':
      return 'Approved';
    case 'changes_requested':
      return 'Changes requested';
    case 'failed':
      return 'Review failed';
  }
}

export function ciLabel(s: CIState): string {
  switch (s) {
    case 'none':
      return 'no CI';
    case 'pending':
      return 'running';
    case 'passed':
      return 'passed';
    case 'failed':
      return 'failed';
  }
}
