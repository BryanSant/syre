import { type Accessor, createEffect, createMemo, createSignal } from 'solid-js';
import type { ActivityNode } from '../../../core/models/activity.models';

/** One sub-agent tab under a session: its node id, and its node (live, else last seen). */
export interface SubagentTabEntry {
  id: string;
  job: ActivityNode | null;
}

/**
 * The tabs shown: the ones opened, and the focused sub-agent even when it was never
 * opened here (focused from the Work Pipeline before this view mounted), so a sub-agent's
 * transcript never shows without its tab and the way back to Main.
 */
export function visibleTabIds(open: readonly string[], focused: string | null): readonly string[] {
  return focused && !open.includes(focused) ? [...open, focused] : open;
}

/** What shows after closing a tab: the same view, unless it was the one closed; then the last tab left, else Main (null). */
export function focusAfterClose(
  open: readonly string[],
  closed: string,
  focused: string | null,
): string | null {
  if (focused !== closed) return focused;
  const rest = open.filter((id) => id !== closed);
  return rest.length ? rest[rest.length - 1] : null;
}

export interface SubagentTabsOptions {
  /** The session the tabs belong to (a chat or task id): each session keeps its own tabs. */
  parentId: () => string;
  /** The session's live ownership tree (activity.nodes). */
  nodes: () => readonly ActivityNode[] | undefined;
  /** The focused sub-agent (app.ui.focusedSubagent), null for Main. */
  focusedId: () => string | null;
  focus: (id: string | null) => void;
}

export interface SubagentTabs {
  tabs: Accessor<readonly SubagentTabEntry[]>;
  focusedJob: Accessor<ActivityNode | null>;
  close: (id: string) => void;
}

const seenKey = (parent: string, id: string) => `${parent}\u0000${id}`;

/**
 * The sub-agent tab strip's state under one session view: a sub-agent opens a tab when it
 * is focused (from the dock or the Work Pipeline) and keeps it until closed. A tab keeps the
 * last node seen for it, so a finished sub-agent that left the tree keeps its title.
 */
export function createSubagentTabs(opts: SubagentTabsOptions): SubagentTabs {
  const [openBy, setOpenBy] = createSignal<Record<string, readonly string[]>>({});
  const [lastSeen, setLastSeen] = createSignal<Record<string, ActivityNode>>({});

  const openIds = createMemo(() =>
    visibleTabIds(openBy()[opts.parentId()] ?? [], opts.focusedId()),
  );

  const liveNode = (id: string): ActivityNode | undefined =>
    (opts.nodes() ?? []).find((n) => n.id === id);

  // A focused sub-agent keeps its tab after the focus moves on.
  createEffect(
    () => ({ parent: opts.parentId(), id: opts.focusedId() }),
    ({ parent, id }) => {
      if (!id) return;
      setOpenBy((m) => (m[parent]?.includes(id) ? m : { ...m, [parent]: [...(m[parent] ?? []), id] }));
    },
  );

  // Remember the open tabs' nodes, and only theirs.
  createEffect(
    () => {
      const parent = opts.parentId();
      const seen: [string, ActivityNode][] = [];
      for (const id of openIds()) {
        const n = liveNode(id);
        if (n) seen.push([seenKey(parent, id), n]);
      }
      return seen;
    },
    (seen) => {
      if (!seen.length) return;
      setLastSeen((m) => {
        let next = m;
        for (const [k, n] of seen) {
          if (next[k] === n) continue;
          if (next === m) next = { ...m };
          next[k] = n;
        }
        return next;
      });
    },
  );

  const jobOf = (id: string): ActivityNode | null =>
    liveNode(id) ?? lastSeen()[seenKey(opts.parentId(), id)] ?? null;

  const tabs = createMemo<readonly SubagentTabEntry[]>(() =>
    openIds().map((id) => ({ id, job: jobOf(id) })),
  );

  const focusedJob = createMemo(() => {
    const id = opts.focusedId();
    return id ? jobOf(id) : null;
  });

  const close = (id: string) => {
    const parent = opts.parentId();
    const focused = opts.focusedId();
    const next = focusAfterClose(openIds(), id, focused);
    setOpenBy((m) => ({ ...m, [parent]: (m[parent] ?? []).filter((x) => x !== id) }));
    setLastSeen((m) => {
      const k = seenKey(parent, id);
      if (!(k in m)) return m;
      const rest = { ...m };
      delete rest[k];
      return rest;
    });
    if (next !== focused) opts.focus(next);
  };

  return { tabs, focusedJob, close };
}
