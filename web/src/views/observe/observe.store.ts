import { createEffect, createMemo, createRoot, getOwner, type Accessor } from 'solid-js';
import { writableSignal, type WritableSignal } from '../../core/state/orchestrator.store';

export type ObserveLayout = '1x2' | '2x2' | '3x2' | '3x3';

export const OBSERVE_LAYOUTS: ReadonlyArray<{ id: ObserveLayout; label: string; cols: number; rows: number }> = [
  { id: '1x2', label: '1 × 2', cols: 2, rows: 1 },
  { id: '2x2', label: '2 × 2', cols: 2, rows: 2 },
  { id: '3x2', label: '3 × 2', cols: 3, rows: 2 },
  { id: '3x3', label: '3 × 3', cols: 3, rows: 3 },
];

/** Pins beyond this still work, but Observe says it is getting hard to watch. */
export const OBSERVE_SOFT_CAP = 24;
const KEY = 'syre.observe';

interface Persisted {
  pinned: string[];
  layout: ObserveLayout;
}

export function tilesPerPage(layout: ObserveLayout): number {
  const l = OBSERVE_LAYOUTS.find((x) => x.id === layout) ?? OBSERVE_LAYOUTS[1];
  return l.cols * l.rows;
}

/** Splits tiles into pages of the layout's size; never reorders. */
export function pageOf<T>(tiles: readonly T[], layout: ObserveLayout, page: number): T[] {
  const n = tilesPerPage(layout);
  return tiles.slice(page * n, page * n + n);
}

export function pageCount(total: number, layout: ObserveLayout): number {
  return Math.max(1, Math.ceil(total / tilesPerPage(layout)));
}

function loadPersisted(): Persisted {
  try {
    const raw = JSON.parse(localStorage.getItem(KEY) || '{}') as Partial<Persisted>;
    const pinned = Array.isArray(raw.pinned) ? raw.pinned.filter((x): x is string => typeof x === 'string') : [];
    const layout = raw.layout && OBSERVE_LAYOUTS.some((l) => l.id === raw.layout) ? raw.layout : '2x2';
    return { pinned, layout };
  } catch {
    return { pinned: [], layout: '2x2' };
  }
}

/**
 * Observe's pinned sessions (in the user's order: tiles never move on their own) and its
 * layout, kept across reloads.
 */
export class ObserveStore {
  readonly pinned: WritableSignal<string[]>;
  readonly layout: WritableSignal<ObserveLayout>;
  readonly page = writableSignal(0);
  readonly overSoftCap: Accessor<boolean>;

  private stopRoot: (() => void) | null = null;

  constructor() {
    const initial = loadPersisted();
    this.pinned = writableSignal<string[]>(initial.pinned);
    this.layout = writableSignal<ObserveLayout>(initial.layout);
    this.overSoftCap = createMemo(() => this.pinned().length > OBSERVE_SOFT_CAP);

    const wireEffect = () => {
      createEffect(
        () => ({ pinned: this.pinned(), layout: this.layout() }),
        (state: Persisted) => {
          try {
            localStorage.setItem(KEY, JSON.stringify(state));
          } catch {
            // storage unavailable
          }
        },
      );
    };

    if (getOwner()) {
      wireEffect();
    } else {
      createRoot((dispose) => {
        this.stopRoot = dispose;
        wireEffect();
      });
    }
  }

  dispose(): void {
    this.stopRoot?.();
    this.stopRoot = null;
  }

  isPinned(id: string): boolean {
    return this.pinned().includes(id);
  }

  pin(id: string): void {
    this.pinned.update((l) => (l.includes(id) ? l : [...l, id]));
  }

  unpin(id: string): void {
    this.pinned.update((l) => l.filter((x) => x !== id));
  }

  togglePin(id: string): void {
    this.pinned.update((l) => (l.includes(id) ? l.filter((x) => x !== id) : [...l, id]));
  }

  /** Moves a pinned tile one place earlier (-1) or later (+1): only the user reorders. */
  move(id: string, delta: -1 | 1): void {
    this.pinned.update((prev) => {
      const i = prev.indexOf(id);
      const j = i + delta;
      if (i < 0 || j < 0 || j >= prev.length) return prev;
      const list = [...prev];
      [list[i], list[j]] = [list[j], list[i]];
      return list;
    });
  }

  setLayout(l: ObserveLayout): void {
    this.layout.set(l);
    this.page.set(0);
  }

  /** Drops pins whose session no longer exists. */
  prune(known: (id: string) => boolean): void {
    this.pinned.update((prev) => {
      const kept = prev.filter(known);
      return kept.length === prev.length ? prev : kept;
    });
  }
}
