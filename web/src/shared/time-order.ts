/**
 * Orders the hub's timestamps by time, never as strings: Go writes RFC 3339 with its
 * fraction's trailing zeros trimmed ("…:05Z", "…:05.3Z", "…:05.25Z"), so a string
 * comparison puts "…:05Z" after "…:05.3Z", and a newer update could lose to an older one
 * within the same second.
 */

/** Milliseconds since the epoch, 0 for a missing or unreadable time. */
export function timeMs(iso: string | null | undefined): number {
  return iso ? Date.parse(iso) || 0 : 0;
}

/** a - b by time: negative when a is earlier (for sort, oldest first). */
export function compareTimes(a: string | null | undefined, b: string | null | undefined): number {
  return timeMs(a) - timeMs(b);
}
