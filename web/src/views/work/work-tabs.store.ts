import { createEffect, createMemo, createRoot, getOwner, type Accessor } from 'solid-js';
import { writableSignal, type WritableSignal } from '../../core/state/orchestrator.store';
import type { FileViewRequest } from '../../shared/file-viewer/file-view-model';

export const WORK_TABS_KEY = 'syre.work.tabs';

/** A tab next to the orchestrator: a session (task or chat id), a utility terminal, or a docked file viewer (SYR-48ZVG). */
export type WorkTab =
  | { kind: 'session'; id: string }
  | { kind: 'terminal'; id: string }
  | { kind: 'file'; key: string; req: FileViewRequest };

/**
 * The tabs open next to the pinned Orchestrator tab in Work, in order: sessions by work
 * item id, utility terminals by task id, and file viewers docked from a tool card. Which
 * one is active comes from the URL (/work/<sid>, /work?file=<key>); this only
 * remembers what is open, across reloads.
 */
export class WorkTabsStore {
  readonly tabs: WritableSignal<WorkTab[]>;
  /** The session and terminal tabs' ids, in order. */
  readonly ids: Accessor<string[]>;

  private latestTabs: WorkTab[];
  private stopRoot: (() => void) | null = null;

  constructor() {
    const initial = load();
    this.latestTabs = initial;

    this.tabs = writableSignal<WorkTab[]>(initial, (next) => {
      this.latestTabs = next;
    });

    this.ids = createMemo(() => this.tabs().flatMap((t) => (t.kind === 'file' ? [] : [t.id])));

    const wireEffect = () => {
      createEffect(
        () => this.tabs(),
        (tabs) => {
          try {
            localStorage.setItem(WORK_TABS_KEY, JSON.stringify(tabs));
          } catch {
            // storage unavailable: tabs last for this page only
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

  add(id: string): void {
    this.tabs.update((l) => (l.some((t) => t.kind !== 'file' && t.id === id) ? l : [...l, { kind: 'session', id }]));
  }

  /** Replaces an open session tab in place (e.g. /clear swapping the old tab for the new session). */
  replace(oldId: string, newId: string): void {
    this.tabs.update((l) => {
      const i = l.findIndex((t) => t.kind === 'session' && t.id === oldId);
      if (i < 0) return l.some((t) => t.kind === 'session' && t.id === newId) ? l : [...l, { kind: 'session', id: newId }];
      const next = l.filter((t, j) => j === i || !(t.kind === 'session' && t.id === newId));
      const idx = next.findIndex((t) => t.kind === 'session' && t.id === oldId);
      if (idx >= 0) next[idx] = { kind: 'session', id: newId };
      return next;
    });
  }

  /** Opens a manual terminal as a utility tab (once per task id). */
  addTerminal(id: string): void {
    this.tabs.update((l) => (l.some((t) => t.kind !== 'file' && t.id === id) ? l : [...l, { kind: 'terminal', id }]));
  }

  /** Docks a file viewer as a tab (once per key). */
  addFile(key: string, req: FileViewRequest): void {
    this.tabs.update((l) => (l.some((t) => t.kind === 'file' && t.key === key) ? l : [...l, { kind: 'file', key, req }]));
  }

  file(key: string): FileViewRequest | null {
    const t = this.tabs().find((x) => x.kind === 'file' && x.key === key);
    return t?.kind === 'file' ? t.req : null;
  }

  /**
   * Closes a session, terminal (by id), or file tab (by key); returns the tab that should
   * become active, a neighbour (`{ kind, id|key }`), or null for the orchestrator.
   */
  closeTab(idOrKey: string): WorkTab | null {
    const list = this.latestTabs;
    const i = list.findIndex((t) => tabId(t) === idOrKey);
    if (i < 0) return null;
    const next = list.filter((_, j) => j !== i);
    this.tabs.set(next);
    return next[Math.max(0, i - 1)] ?? null;
  }

  /** Closes a session or terminal tab; returns the next session/terminal id, or '' for the orchestrator. */
  close(id: string): string {
    const next = this.closeTab(id);
    return next && next.kind !== 'file' ? next.id : '';
  }

  /**
   * Drops session/terminal tabs whose item no longer exists, and the file tabs of those
   * sessions (call once the stores have loaded). known gets a work item id; a file tab's
   * session is known when its chat or task id is.
   */
  prune(known: (id: string) => boolean): void {
    this.tabs.update((prev) => {
      const kept = prev.filter((t) =>
        t.kind === 'file' ? !t.req.source || known(t.req.source.id) : known(t.id),
      );
      return kept.length === prev.length ? prev : kept;
    });
  }
}

/** A tab's id in the strip: the session/terminal id, or the file key. */
export function tabId(t: WorkTab): string {
  return t.kind === 'file' ? t.key : t.id;
}

function load(): WorkTab[] {
  try {
    const raw = localStorage.getItem(WORK_TABS_KEY);
    if (raw === null) return [];
    const v = JSON.parse(raw) as unknown;
    return Array.isArray(v) ? v.filter(isTab) : [];
  } catch {
    return [];
  }
}

function isTab(x: unknown): x is WorkTab {
  if (!x || typeof x !== 'object') return false;
  const t = x as Record<string, unknown>;
  if (t['kind'] === 'session' || t['kind'] === 'terminal') return typeof t['id'] === 'string';
  if (t['kind'] === 'file') {
    const r = t['req'] as Record<string, unknown> | undefined;
    return (
      typeof t['key'] === 'string' &&
      !!r &&
      typeof r['path'] === 'string' &&
      (r['mode'] === 'file' || r['mode'] === 'diff')
    );
  }
  return false;
}
