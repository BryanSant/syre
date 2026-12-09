/**
 * How durations and ages read everywhere: one rounding and one shape, so 90 seconds is
 * "1m 30s" in every view.
 */

/**
 * A duration in ms, in at most two units: "45s", "1m 30s", "2m", "1h 5m", "2d 3h".
 * Under a second it is '' unless subsecond ("0.4s", "<0.1s"); coarse leaves out seconds
 * once it reaches a minute ("4m"), for a live counter or a median. '' when unknown or
 * negative.
 */
export function formatDuration(
  ms: number | undefined,
  opts: { subsecond?: boolean; coarse?: boolean } = {},
): string {
  if (ms === undefined || !Number.isFinite(ms) || ms < 0) return '';
  if (ms < 1000) {
    if (!opts.subsecond) return '';
    return ms < 100 ? '<0.1s' : `${(ms / 1000).toFixed(1)}s`;
  }
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return opts.coarse || s % 60 === 0 ? `${m}m` : `${m}m ${s % 60}s`;
  const h = Math.floor(m / 60);
  if (h < 24) return m % 60 ? `${h}h ${m % 60}m` : `${h}h`;
  const d = Math.floor(h / 24);
  return h % 24 ? `${d}d ${h % 24}h` : `${d}d`;
}

/** Epoch ms of a wire time or an epoch ms; NaN when unknown. */
function atMs(at: string | number | undefined): number {
  if (typeof at === 'number') return at > 0 ? at : Number.NaN;
  return at ? Date.parse(at) : Number.NaN;
}

/**
 * How long ago a time was (a wire time or epoch ms): "just now", "5 min ago", "3 h ago",
 * "yesterday", "4 days ago"; '' when unknown.
 */
export function timeAgo(at: string | number | undefined, now = Date.now()): string {
  const ms = now - atMs(at);
  if (!Number.isFinite(ms)) return '';
  if (ms < 60_000) return 'just now';
  const min = Math.floor(ms / 60_000);
  if (min < 60) return `${min} min ago`;
  const h = Math.floor(min / 60);
  if (h < 24) return `${h} h ago`;
  const d = Math.floor(h / 24);
  return d === 1 ? 'yesterday' : `${d} days ago`;
}

/**
 * How long something has gone on since a time (a wire time or epoch ms), coarse, for a
 * live counter: "0s", "45s", "12m", "3h 5m", "2d 3h"; '' when unknown.
 */
export function elapsedSince(at: string | number | undefined, now = Date.now()): string {
  const ms = now - atMs(at);
  if (!Number.isFinite(ms)) return '';
  return formatDuration(Math.max(0, ms), { coarse: true }) || '0s';
}

/** A wire time in full, local, for a title; '' when unknown. */
export function absoluteTime(iso: string | undefined): string {
  if (!iso) return '';
  const t = Date.parse(iso);
  return Number.isFinite(t) ? new Date(t).toLocaleString() : '';
}
