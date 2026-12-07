/**
 * Pure helpers over a chat's turn snapshots: the per-turn change badge, live rows merged
 * into the list, and what a turn's actions may do.
 */
import type { ChatSnapshots, DiffStats, FileChange, RepoSnapshot, SnapshotSkip, TurnSnapshots } from './snapshot.models';

/** "+42 −8 · 3 files". */
export function statsLabel(s: DiffStats): string {
  const files = s.files_changed === 1 ? '1 file' : `${s.files_changed} files`;
  return `+${s.insertions} −${s.deletions} · ${files}`;
}

/** What a turn's badge says, from its repos' rows. */
export type TurnBadge =
  | { kind: 'changes'; stats: DiffStats; skipped: SnapshotSkip[] }
  | { kind: 'unchanged'; skipped: SnapshotSkip[] }
  | { kind: 'pending' }
  | { kind: 'failed'; error: string }
  | { kind: 'none'; error: string };

export function turnBadge(t: TurnSnapshots): TurnBadge {
  const repos = t.repos;
  const skipped = repos.flatMap((r) => r.skipped ?? []);
  if (repos.some((r) => r.state === 'pending')) return { kind: 'pending' };
  const failed = repos.find((r) => r.state === 'failed');
  if (failed && repos.every((r) => r.state !== 'stored')) return { kind: 'failed', error: failed.error ?? '' };
  if (repos.length > 0 && repos.every((r) => r.state === 'none')) return { kind: 'none', error: repos[0].error ?? '' };
  if (t.stats.files_changed === 0) return { kind: 'unchanged', skipped };
  return { kind: 'changes', stats: t.stats, skipped };
}

/** The turn's changed files across its repos, repo first when there are several. */
export function turnFiles(t: TurnSnapshots): { repo: string; file: FileChange }[] {
  return t.repos.flatMap((r) => r.files.map((file) => ({ repo: r.repo, file })));
}

/** Whether every repo of the turn is in the hub's shadow repo (diff, fork and revert need it). */
export function turnStored(t: TurnSnapshots): boolean {
  return t.repos.length > 0 && t.repos.some((r) => r.state === 'stored') && !t.repos.some((r) => r.state === 'pending');
}

function sum(rows: RepoSnapshot[]): DiffStats {
  return rows.reduce(
    (s, r) => ({
      files_changed: s.files_changed + r.stats.files_changed,
      insertions: s.insertions + r.stats.insertions,
      deletions: s.deletions + r.stats.deletions,
    }),
    { files_changed: 0, insertions: 0, deletions: 0 },
  );
}

/**
 * The chat's turns with one live row (fleet.update turn_snapshot) merged in: the turn of
 * its seq made or updated, the repo's row replaced, the totals summed again. Pure.
 */
export function applyTurnSnapshot(view: ChatSnapshots, row: RepoSnapshot): ChatSnapshots {
  const turns = [...view.turns];
  let i = turns.findIndex((t) => t.seq === row.seq);
  if (i < 0) {
    turns.push({ seq: row.seq, turn_id: row.turn_id, created_at: row.created_at, stats: { files_changed: 0, insertions: 0, deletions: 0 }, repos: [] });
    turns.sort((a, b) => a.seq - b.seq);
    i = turns.findIndex((t) => t.seq === row.seq);
  }
  const t = turns[i];
  const repos = [...t.repos.filter((r) => r.repo_id !== row.repo_id), row].sort((a, b) => a.repo.localeCompare(b.repo));
  turns[i] = { ...t, turn_id: t.turn_id || row.turn_id, repos, stats: sum(repos) };
  return { ...view, turns, latest_seq: Math.max(view.latest_seq, row.seq) };
}

/** The turn of a transcript turn id, if the hub recorded one. */
export function turnOf(view: ChatSnapshots | undefined, turnId: string): TurnSnapshots | undefined {
  if (!view || !turnId) return undefined;
  return view.turns.find((t) => t.turn_id === turnId);
}

/** A short commit for display. */
export function shortSha(sha: string | undefined): string {
  return (sha ?? '').slice(0, 10);
}
