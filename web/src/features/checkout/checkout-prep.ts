/**
 * Checkout prep (docs/design/checkouts.md): a repo's .syre/checkout.toml links ignored files
 * into each new checkout and runs a prepare script before the agent starts. A failure fails
 * the dispatch with a digest whose failure category is "prepare" (the script's redacted last
 * output lines) and escalates the issue to Decisions: a retry fails the same way until the
 * repo or the machine is fixed.
 */

import type { Issue, RunDigest, Task } from '../../core/models/syre.models';
import { compareTimes } from '../../shared/time-order';

/** An issue whose latest run failed in checkout prep. */
export interface PrepareFailure {
  issue: Issue;
  task: Task;
  /** The prepare script's (or the linking's) last output lines, redacted on the machine. */
  tail: string[];
  machine?: string;
  at: string;
}

/** A run digest from its JSON (null when it does not parse). */
export function parseDigest(raw: string | undefined): RunDigest | null {
  if (!raw) return null;
  try {
    const d = JSON.parse(raw) as RunDigest;
    return d && typeof d === 'object' ? d : null;
  } catch {
    return null;
  }
}

/** Whether a digest says checkout prep failed. */
export function isPrepareFailure(d: RunDigest | null | undefined): boolean {
  return d?.failure?.category === 'prepare';
}

/**
 * The issues waiting for a person because their latest run failed in checkout prep: each
 * awaiting_decision issue whose newest task's digest has failure category "prepare".
 */
export function prepareFailures(issues: readonly Issue[], tasks: readonly Task[]): PrepareFailure[] {
  const latest = new Map<string, Task>();
  for (const t of tasks) {
    if (!t.issue_id) continue;
    const cur = latest.get(t.issue_id);
    if (!cur || compareTimes(t.created_at, cur.created_at) > 0) latest.set(t.issue_id, t);
  }
  const out: PrepareFailure[] = [];
  for (const issue of issues) {
    if (issue.status !== 'awaiting_decision') continue;
    const task = latest.get(issue.id);
    if (!task) continue;
    const d = parseDigest(task.digest_json);
    if (!isPrepareFailure(d)) continue;
    out.push({
      issue,
      task,
      tail: (d?.failure?.tail ?? []).filter((l) => l !== undefined),
      machine: d?.machine,
      at: task.completed_at || task.created_at,
    });
  }
  return out.sort((a, b) => compareTimes(a.at, b.at) || a.issue.id.localeCompare(b.issue.id));
}

/** A prepare script's run in words: "exit 2 after 1.4s", "timed out after 30s". */
export function prepareRunText(p: { exit: number; timed_out?: boolean; duration_ms: number }): string {
  const secs = p.duration_ms >= 10_000 ? `${Math.round(p.duration_ms / 1000)}s` : `${(p.duration_ms / 1000).toFixed(1)}s`;
  if (p.timed_out) return `timed out after ${secs}`;
  return p.exit === 0 ? `passed in ${secs}` : `exit ${p.exit} after ${secs}`;
}
