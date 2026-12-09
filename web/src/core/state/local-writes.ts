/**
 * Local writes (socket pushes and this browser's own edits) by record key, so a REST list
 * that was in flight while they happened neither wipes nor resurrects them: take a mark
 * before the request, then merge its rows with mergeFresh(…, writes.since(mark)).
 */
export class LocalWrites {
  private rev = 0;
  private readonly at = new Map<string, number>();

  mark(): number {
    return this.rev;
  }

  touch(key: string): void {
    this.at.set(key, ++this.rev);
  }

  /** Whether a key was written after the mark. */
  since(mark: number): (key: string) => boolean {
    return (key) => (this.at.get(key) ?? 0) > mark;
  }
}

/**
 * The hub's list with the local writes made while it was in flight laid over it: a fresh
 * local record replaces the hub's, a fresh removal drops it, a fresh addition is kept.
 * Anything else is the hub's (a row it no longer has is dropped).
 */
export function mergeFresh<T>(
  server: readonly T[],
  local: readonly T[],
  key: (t: T) => string,
  fresh: (key: string) => boolean,
): T[] {
  const localBy = new Map(local.map((t) => [key(t), t]));
  const out: T[] = [];
  const listed = new Set<string>();
  for (const t of server) {
    const k = key(t);
    listed.add(k);
    if (!fresh(k)) out.push(t);
    else if (localBy.has(k)) out.push(localBy.get(k)!);
  }
  for (const [k, t] of localBy) if (!listed.has(k) && fresh(k)) out.push(t);
  return out;
}
