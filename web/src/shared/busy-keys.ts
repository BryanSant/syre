import { writableSignal } from '../core/state/orchestrator.store';

/** The keys (ids) a store has a call in flight for, so their buttons show busy. */
export class BusyKeys {
  private readonly keys = writableSignal<Readonly<Record<string, true>>>({});

  /** Whether a call is in flight for key (reactive). */
  has(key: string): boolean {
    return !!this.keys()[key];
  }

  add(key: string): void {
    this.keys.update((k) => ({ ...k, [key]: true }));
  }

  remove(key: string): void {
    this.keys.update((k) => {
      const next = { ...k };
      delete next[key];
      return next;
    });
  }
}
