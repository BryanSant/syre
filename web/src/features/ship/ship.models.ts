/**
 * The Ship view (docs/design/factory.md): each project's environments with the release
 * they run, its recent deploys, its open incidents and the deploys waiting for approval,
 * under one line saying how fast and how often people approve (are the taps rubber stamps?).
 */

/** The window the decision timing line covers. */
export const DECISION_WINDOW_DAYS = 30;

/** How many recent deploys a project shows. */
export const RECENT_DEPLOYS = 10;

/**
 * How people decided over a window (GET /api/review-decisions and /api/deploy-decisions):
 * Review's decisions on issues' work, or deploy approvals.
 */
export interface DecisionSummary {
  /** RFC 3339: the window's start. */
  since: string;
  decisions: number;
  approved: number;
  /** Review: changes requested; deploy approvals: denied. */
  rejected: number;
  /** Decisions that were the first on their item (a Review's first look at an issue's work; every deploy approval). */
  first_looks: number;
  /** Of those, approved (Review: approved without changes). */
  approved_first_look: number;
  /** Median seconds from when the decision became available to when it was made (0 when none). */
  median_seconds: number;
}

/** A duration in seconds, short: "45s", "4m", "1h 5m", "2d 3h". */
export function shortDuration(seconds: number): string {
  const s = Math.max(0, Math.round(seconds));
  if (s < 60) return `${s}s`;
  const m = Math.round(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return m % 60 ? `${h}h ${m % 60}m` : `${h}h`;
  const d = Math.floor(h / 24);
  return h % 24 ? `${d}d ${h % 24}h` : `${d}d`;
}

/** The share of first looks approved, as "83%", or "—" with no first look. */
export function firstLookPercent(s: DecisionSummary): string {
  return s.first_looks > 0 ? `${Math.round((100 * s.approved_first_look) / s.first_looks)}%` : '—';
}

function plural(n: number, word: string): string {
  return `${n} ${word}${n === 1 ? '' : 's'}`;
}

/**
 * "Last 30 days · Review: 12 decisions, median 4m, 83% approved without changes · Deploy
 * approvals: 5, median 2m, 100% approved". A summary that could not be read is left out;
 * '' when neither could.
 */
export function decisionTimingLine(review: DecisionSummary | null, deploy: DecisionSummary | null, days = DECISION_WINDOW_DAYS): string {
  const parts: string[] = [];
  if (review) {
    parts.push(
      review.decisions
        ? `Review: ${plural(review.decisions, 'decision')}, median ${shortDuration(review.median_seconds)}, ${firstLookPercent(review)} approved without changes`
        : 'Review: no decisions',
    );
  }
  if (deploy) {
    parts.push(
      deploy.decisions
        ? `Deploy approvals: ${deploy.decisions}, median ${shortDuration(deploy.median_seconds)}, ${firstLookPercent(deploy)} approved`
        : 'Deploy approvals: none',
    );
  }
  return parts.length ? [`Last ${days} days`, ...parts].join(' · ') : '';
}

/** "just now", "5 min ago", "3 h ago", "yesterday", "4 days ago". */
export function ago(iso: string | undefined, now = Date.now()): string {
  if (!iso) return '';
  const ms = now - Date.parse(iso);
  if (!Number.isFinite(ms)) return '';
  if (ms < 60_000) return 'just now';
  const min = Math.floor(ms / 60_000);
  if (min < 60) return `${min} min ago`;
  const h = Math.floor(min / 60);
  if (h < 24) return `${h} h ago`;
  const d = Math.floor(h / 24);
  return d === 1 ? 'yesterday' : `${d} days ago`;
}

/** A timestamp in full, for a title. */
export function absoluteTime(iso: string | undefined): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  return Number.isFinite(t) ? new Date(t).toLocaleString() : '';
}
