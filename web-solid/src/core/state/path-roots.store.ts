import { createSignal, type Accessor, type Setter } from 'solid-js';
import type { ApiClientService } from '../services/api-client.service';
import type { PathRoots, TranscriptSource } from '../models/file-view.models';

const STORAGE_KEY = 'syre.path-roots.v1';
/** Sessions remembered across reloads (newest kept). */
const KEEP = 200;
/** A failed fetch (machine offline) is tried again after this long. */
const RETRY_MS = 60_000;

/**
 * The repo roots, home and cwd each session's paths are shown from (SYR-AGZBX), fetched
 * once per session from its machine and remembered across reloads, so a path still
 * shows from its repo while the machine is offline.
 */
export class PathRootsStore {
  private readonly byKey: Accessor<Record<string, PathRoots>>;
  private readonly setByKey: Setter<Record<string, PathRoots>>;
  private readonly pending = new Map<string, number>();

  constructor(private readonly api: ApiClientService) {
    const [byKey, setByKey] = createSignal<Record<string, PathRoots>>(load());
    this.byKey = byKey;
    this.setByKey = setByKey;
  }

  /** The session's roots (null until known); asking starts the fetch. */
  roots(src: TranscriptSource | null | undefined): Accessor<PathRoots | null> {
    if (!src?.id) return () => null;
    const key = keyOf(src);
    this.ensure(src, key);
    return () => this.byKey()[key] ?? null;
  }

  /** The roots now, without a signal (null until known). */
  peek(src: TranscriptSource | null | undefined): PathRoots | null {
    if (!src?.id) return null;
    const key = keyOf(src);
    this.ensure(src, key);
    return this.byKey()[key] ?? null;
  }

  private ensure(src: TranscriptSource, key: string): void {
    const last = this.pending.get(key);
    if (last !== undefined && (last === 0 || Date.now() - last < RETRY_MS)) return;
    // A remembered answer is shown at once and refreshed once per page load.
    this.pending.set(key, 0);
    this.api.getPathRoots(src).then(
      (r) => {
        if (!r || typeof r !== 'object') return;
        const clean: PathRoots = {
          home: r.home || '',
          cwd: r.cwd || '',
          roots: Array.isArray(r.roots) ? r.roots.filter((x) => x && x.path) : [],
        };
        this.setByKey((m) => {
          const next = { ...m, [key]: clean };
          save(next);
          return next;
        });
      },
      () => this.pending.set(key, Date.now()),
    );
  }
}

function keyOf(src: TranscriptSource): string {
  return `${src.scope}:${src.id}`;
}

function load(): Record<string, PathRoots> {
  try {
    const v = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}') as unknown;
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, PathRoots>) : {};
  } catch {
    return {};
  }
}

function save(m: Record<string, PathRoots>): void {
  try {
    const keys = Object.keys(m);
    const kept =
      keys.length > KEEP
        ? Object.fromEntries(keys.slice(keys.length - KEEP).map((k) => [k, m[k]]))
        : m;
    localStorage.setItem(STORAGE_KEY, JSON.stringify(kept));
  } catch {
    // storage unavailable: roots last for this page only
  }
}
