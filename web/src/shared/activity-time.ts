/**
 * Pure UTC-to-local timestamp and duration formatters for chat transcripts and activity traces.
 * All stored timestamps are RFC 3339 UTC strings; display uses the viewer's local timezone.
 */

/** Parses an ISO/RFC 3339 timestamp into epoch milliseconds, or NaN when missing/invalid. */
export function parseTimeMs(iso: string | undefined): number {
  if (!iso) return Number.NaN;
  return Date.parse(iso);
}

/** Returns non-negative elapsed milliseconds between two ISO timestamps, or undefined when invalid. */
export function durationMsBetween(from: string | undefined, to: string | undefined): number | undefined {
  const a = parseTimeMs(from);
  const b = parseTimeMs(to);
  if (!Number.isFinite(a) || !Number.isFinite(b) || b < a) return undefined;
  return b - a;
}

/**
 * Formats a duration in milliseconds as a concise human string:
 * - under 1s: "" by default (or "<1s" when showSubsecond is true)
 * - 1s..59s: "14s"
 * - 1m..59m: "2m 05s"
 * - 1h+: "1h 04m"
 */
export function formatDurationMs(
  ms: number | undefined,
  opts: { showSubsecond?: boolean } = {},
): string {
  if (ms === undefined || !Number.isFinite(ms) || ms < 0) return '';
  if (ms < 1000) {
    if (!opts.showSubsecond) return '';
    return ms < 100 ? '<0.1s' : `${(ms / 1000).toFixed(1)}s`;
  }
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(s % 60).padStart(2, '0')}s`;
  return `${Math.floor(m / 60)}h ${String(m % 60).padStart(2, '0')}m`;
}

/**
 * Formats a turn's duration, splitting agent working time from waiting-on-user time when
 * the user spent at least 1s answering elicitations.
 */
export function formatTurnDuration(
  durationMs: number | undefined,
  waitDurationMs: number | undefined,
): string {
  if (durationMs === undefined || !Number.isFinite(durationMs) || durationMs < 1000) return '';
  const wait =
    waitDurationMs !== undefined && Number.isFinite(waitDurationMs) && waitDurationMs >= 1000
      ? Math.min(waitDurationMs, durationMs)
      : 0;
  if (wait <= 0) return formatDurationMs(durationMs);
  const work = Math.max(0, durationMs - wait);
  const workStr = formatDurationMs(work, { showSubsecond: work > 0 });
  const waitStr = formatDurationMs(wait);
  if (workStr && waitStr) return `${workStr} working · ${waitStr} waiting`;
  return waitStr ? `${waitStr} waiting` : formatDurationMs(durationMs);
}

/** Formats a UTC ISO timestamp in the user's local timezone as a compact wall-clock time. */
export function formatLocalTime(iso: string | undefined, withSeconds = true): string {
  const ms = parseTimeMs(iso);
  if (!Number.isFinite(ms)) return '';
  return new Date(ms).toLocaleTimeString(undefined, {
    hour: 'numeric',
    minute: '2-digit',
    ...(withSeconds ? { second: '2-digit' } : {}),
  });
}

/** Formats a UTC ISO timestamp as a full local date + time + timezone abbreviation. */
export function formatLocalDateTime(iso: string | undefined): string {
  const ms = parseTimeMs(iso);
  if (!Number.isFinite(ms)) return '';
  return new Date(ms).toLocaleString(undefined, {
    dateStyle: 'medium',
    timeStyle: 'long',
  });
}

/**
 * Builds a rich tooltip describing an activity's local start/end timestamps, duration,
 * and UTC reference time.
 */
export function formatSpanTooltip(opts: {
  startedAt?: string;
  endedAt?: string;
  durationMs?: number;
  waitDurationMs?: number;
}): string {
  const lines: string[] = [];
  const startLocal = formatLocalDateTime(opts.startedAt);
  const endLocal = formatLocalDateTime(opts.endedAt);
  const hasDistinctEnd = !!endLocal && opts.endedAt !== opts.startedAt;

  if (startLocal && hasDistinctEnd) {
    lines.push(`Started: ${startLocal}`);
    lines.push(`Ended: ${endLocal}`);
  } else if (startLocal) {
    lines.push(startLocal);
  } else if (endLocal) {
    lines.push(endLocal);
  }

  const dur =
    opts.durationMs !== undefined
      ? opts.durationMs
      : durationMsBetween(opts.startedAt, opts.endedAt);
  const durText = formatTurnDuration(dur, opts.waitDurationMs) || formatDurationMs(dur, { showSubsecond: true });
  if (durText) lines.push(`Duration: ${durText}`);

  const utcRef = opts.startedAt || opts.endedAt;
  if (utcRef && Number.isFinite(parseTimeMs(utcRef))) {
    lines.push(`UTC: ${new Date(utcRef).toISOString()}`);
  }
  return lines.join('\n');
}

/** Returns a local YYYY-MM-DD key for grouping/day-divider detection. */
export function localDayKey(iso: string | undefined): string {
  const ms = parseTimeMs(iso);
  if (!Number.isFinite(ms)) return '';
  const d = new Date(ms);
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
}

/** Formats a local day divider label ("Today", "Yesterday", or localized date). */
export function formatDayDivider(iso: string, now: Date = new Date()): string {
  const ms = parseTimeMs(iso);
  if (!Number.isFinite(ms)) return '';
  const d = new Date(ms);
  const todayKey = localDayKey(now.toISOString());
  const key = localDayKey(iso);
  if (key === todayKey) return 'Today';
  const yesterday = new Date(now.getFullYear(), now.getMonth(), now.getDate() - 1);
  if (key === localDayKey(yesterday.toISOString())) return 'Yesterday';
  return d.toLocaleDateString(undefined, {
    weekday: 'short',
    month: 'short',
    day: 'numeric',
    ...(d.getFullYear() !== now.getFullYear() ? { year: 'numeric' } : {}),
  });
}
