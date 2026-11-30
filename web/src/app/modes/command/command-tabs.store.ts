import { Injectable, computed, effect, signal } from '@angular/core';
import type { FileViewRequest } from '../../shared/file-viewer/file-view-model';

/** The v1 list (session ids only), read once to migrate. */
export const COMMAND_TABS_KEY_V1 = 'syre.command.tabs.v1';
export const COMMAND_TABS_KEY = 'syre.command.tabs.v2';

/** A tab next to the commander: a session (task or chat id), or a docked file viewer (SYR-48ZVG). */
export type CommandTab =
  { kind: 'session'; id: string } | { kind: 'file'; key: string; req: FileViewRequest };

/**
 * The tabs open next to the pinned Commander tab in Command, in order: sessions by work
 * item id, and file viewers docked from a tool card. Which one is active comes from the
 * URL (/command/<sid>, /command?file=<key>); this only remembers what is open, across
 * reloads.
 */
@Injectable({ providedIn: 'root' })
export class CommandTabsStore {
  readonly tabs = signal<CommandTab[]>(load());
  /** The session tabs' ids, in order. */
  readonly ids = computed(() => this.tabs().flatMap((t) => (t.kind === 'session' ? [t.id] : [])));

  constructor() {
    effect(() => {
      try {
        localStorage.setItem(COMMAND_TABS_KEY, JSON.stringify(this.tabs()));
      } catch {
        // storage unavailable: tabs last for this page only
      }
    });
  }

  add(id: string): void {
    if (!this.ids().includes(id)) this.tabs.update((l) => [...l, { kind: 'session', id }]);
  }

  /** Docks a file viewer as a tab (once per key). */
  addFile(key: string, req: FileViewRequest): void {
    if (!this.file(key)) this.tabs.update((l) => [...l, { kind: 'file', key, req }]);
  }

  file(key: string): FileViewRequest | null {
    const t = this.tabs().find((x) => x.kind === 'file' && x.key === key);
    return t?.kind === 'file' ? t.req : null;
  }

  /**
   * Closes a session tab (by id) or file tab (by key); returns the tab that should become
   * active, a neighbour (`{ kind, id|key }`), or null for the commander.
   */
  closeTab(idOrKey: string): CommandTab | null {
    const list = this.tabs();
    const i = list.findIndex((t) => tabId(t) === idOrKey);
    if (i < 0) return null;
    const next = list.filter((_, j) => j !== i);
    this.tabs.set(next);
    return next[Math.max(0, i - 1)] ?? null;
  }

  /** Closes a session tab; returns the session id that should become active, or '' for the commander. */
  close(id: string): string {
    const next = this.closeTab(id);
    return next?.kind === 'session' ? next.id : '';
  }

  /**
   * Drops session tabs whose session no longer exists, and the file tabs of those
   * sessions (call once the stores have loaded). known gets a work item id; a file tab's
   * session is known when its chat or task id is.
   */
  prune(known: (id: string) => boolean): void {
    const kept = this.tabs().filter((t) =>
      t.kind === 'session' ? known(t.id) : !t.req.source || known(t.req.source.id),
    );
    if (kept.length !== this.tabs().length) this.tabs.set(kept);
  }
}

/** A tab's id in the strip: the session id, or the file key. */
export function tabId(t: CommandTab): string {
  return t.kind === 'session' ? t.id : t.key;
}

function load(): CommandTab[] {
  try {
    const raw = localStorage.getItem(COMMAND_TABS_KEY);
    if (raw !== null) {
      const v = JSON.parse(raw) as unknown;
      return Array.isArray(v) ? v.filter(isTab) : [];
    }
    const old = JSON.parse(localStorage.getItem(COMMAND_TABS_KEY_V1) || '[]') as unknown;
    return Array.isArray(old)
      ? old.filter((x): x is string => typeof x === 'string').map((id) => ({ kind: 'session', id }))
      : [];
  } catch {
    return [];
  }
}

function isTab(x: unknown): x is CommandTab {
  if (!x || typeof x !== 'object') return false;
  const t = x as Record<string, unknown>;
  if (t['kind'] === 'session') return typeof t['id'] === 'string';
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
