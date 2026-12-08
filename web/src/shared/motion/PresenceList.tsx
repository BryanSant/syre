import { For, createEffect, createMemo, createSignal, onSettled, untrack } from 'solid-js';
import type { Accessor } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { afterPaint, animationsEnabled, createArmed, disarm, exitFallbackMs, rearm } from './motion';

/**
 * Where a row is in its life. `entering` is drawn shut for one paint, so the transition to
 * `present` (open) can start; `leaving` shuts it again and it goes when that ends.
 */
export type Presence = 'entering' | 'present' | 'leaving';

interface Entry<T> {
  key: string;
  item: T;
  state: Presence;
  /** Its place among the rows that are not leaving (a leaving row keeps its last one). */
  index: number;
}

interface Snapshot<T> {
  entries: Entry<T>[];
  reset: unknown;
}

export interface PresenceListProps<T> {
  /** The items, in display order. */
  each: readonly T[];
  /** A stable, unique key per item: a row keeps its DOM (and focus) while its key does. */
  keyOf: (item: T) => string;
  /** An update in which this value changes shows the new items at once (switching view). */
  reset?: () => unknown;
  /** The row's element. Default `'li'`. */
  itemAs?: 'li' | 'div';
  /** Classes on each row's element. */
  itemClass?: string | ((item: T) => string | undefined);
  /**
   * The space between rows, in Tailwind spacing units (`1.5` for what `space-y-1.5` gave).
   * Give it here, not as spacing on the list's element: a row's share grows and shrinks
   * with the row, where sibling spacing would drop it at once when the row's node goes.
   */
  gap?: number;
  /** The row's `data-flip-id`, so `createFlip` glides it when the order changes. */
  flipId?: (item: T) => string | undefined;
  /** The row's `data-testid`, dropped while it leaves. */
  itemTestId?: string | ((item: T) => string | undefined);
  /** Renders a row: the latest item for its key, and its place among the rows not leaving. */
  children: (item: Accessor<T>, index: Accessor<number>) => JSX.Element;
}

function allPresent<T>(items: readonly T[], keyOf: (item: T) => string): Entry<T>[] {
  const seen = new Set<string>();
  const out: Entry<T>[] = [];
  for (const item of items) {
    const key = keyOf(item);
    if (seen.has(key)) continue;
    seen.add(key);
    out.push({ key, item, state: 'present', index: out.length });
  }
  return out;
}

/**
 * A keyed vertical list whose rows grow in and shrink out in place (styles.css animates
 * `.sy-presence-item` between `grid-template-rows: 0fr` and `1fr` with a fade), so the rows
 * around them close the gap smoothly instead of jumping.
 *
 * - Rows there on first paint, and rows in an update that changes `reset`, appear at once.
 * - A row whose key stays keeps its DOM node, so focus, hover and scroll stay on it.
 * - A leaving row stays in its place, inert and hidden from assistive technology (and from
 *   tests: its test ids go), until its fade ends or, failing a `transitionend`, the exit
 *   fallback. A row removed before it started to grow goes at once.
 * - Every change is interruptible: a leaving row whose key comes back grows back from where
 *   it was; an entering row removed shrinks back from where it got to.
 * - An update with the same keys (a poll) changes no row's state, so no transition restarts.
 * - Under reduced motion (or without `Element.animate`) every update is instant.
 * - Space between rows is the `gap` prop, never `space-y-*` or `gap` on the list.
 *
 * The rows are derived in a memo, so they reach the DOM in the same flush as the change,
 * before effects run: a `createFlip` on the same rows measures the new layout.
 */
export function PresenceList<T>(props: PresenceListProps<T>) {
  const armed = createArmed();
  // Bumped when an entering row has been painted shut, or a leaving row's exit is over.
  const [settled, setSettled] = createSignal(0);
  const bump = () => setSettled((n) => n + 1);
  const promoted = new Set<string>();
  const finished = new Set<string>();

  const snapshot = createMemo<Snapshot<T>>((prev) => {
    const items = props.each;
    const keyOf = props.keyOf;
    const reset = props.reset?.();
    settled();
    if (!prev || prev.reset !== reset || !armed() || !animationsEnabled()) {
      promoted.clear();
      finished.clear();
      return { entries: allPresent(items, keyOf), reset };
    }

    const next = allPresent(items, keyOf);
    const nextKeys = new Set(next.map((e) => e.key));
    const old = new Map(prev.entries.map((e) => [e.key, e]));

    // A leaving row stays just before the row that followed it, or at the end.
    const leavingBefore = new Map<string | null, Entry<T>[]>();
    let pending: Entry<T>[] = [];
    for (const e of prev.entries) {
      if (nextKeys.has(e.key)) {
        if (pending.length > 0) leavingBefore.set(e.key, pending);
        pending = [];
        continue;
      }
      if (e.state === 'entering') continue; // never grew: nothing to shrink
      if (e.state === 'leaving' && finished.has(e.key)) continue;
      pending.push(e.state === 'leaving' ? e : { ...e, state: 'leaving' });
    }
    if (pending.length > 0) leavingBefore.set(null, pending);

    const entries: Entry<T>[] = [];
    for (const e of next) {
      entries.push(...(leavingBefore.get(e.key) ?? []));
      const was = old.get(e.key);
      let state: Presence;
      if (!was) state = 'entering';
      else if (was.state === 'entering') state = promoted.has(e.key) ? 'present' : 'entering';
      else state = 'present';
      entries.push({ ...e, state });
    }
    entries.push(...(leavingBefore.get(null) ?? []));

    const entering = new Set(entries.filter((e) => e.state === 'entering').map((e) => e.key));
    for (const k of promoted) if (!entering.has(k)) promoted.delete(k);
    for (const k of finished) finished.delete(k);
    return { entries, reset };
  });

  const nodes = new Map<string, HTMLElement>();
  const exitTimers = new Map<string, ReturnType<typeof setTimeout>>();
  // Entering rows waiting to be painted shut, by the paint that will promote them.
  const waitingPaint = new Map<string, object>();
  const paintCancels = new Set<() => void>();

  const finish = (key: string) => {
    const t = exitTimers.get(key);
    if (t === undefined) return;
    clearTimeout(t);
    exitTimers.delete(key);
    finished.add(key);
    bump();
  };

  onSettled(() => () => {
    for (const t of exitTimers.values()) clearTimeout(t);
    exitTimers.clear();
    for (const cancel of paintCancels) cancel();
    paintCancels.clear();
  });

  createEffect(
    () => {
      const entries = snapshot().entries;
      // Where focus is before this update moves rows (a moved node loses focus).
      const active = typeof document === 'undefined' ? null : document.activeElement;
      const list = nodes.values().next().value?.parentElement;
      return { entries, focused: active instanceof HTMLElement && list?.contains(active) ? active : null };
    },
    ({ entries, focused }) => {
      const byKey = new Map(entries.map((e) => [e.key, e]));
      for (const k of nodes.keys()) if (!byKey.has(k)) nodes.delete(k);
      for (const k of waitingPaint.keys()) if (byKey.get(k)?.state !== 'entering') waitingPaint.delete(k);

      // A row that came back (or a reset that showed everything) is reachable again.
      for (const [k, t] of exitTimers) {
        const e = byKey.get(k);
        if (e?.state === 'leaving') continue;
        clearTimeout(t);
        exitTimers.delete(k);
        const node = nodes.get(k);
        if (node) rearm(node);
      }

      const paint = {};
      let toPromote = false;
      for (const e of entries) {
        if (e.state === 'leaving' && !exitTimers.has(e.key)) {
          const node = nodes.get(e.key);
          if (node) disarm(node);
          exitTimers.set(e.key, setTimeout(() => finish(e.key), exitFallbackMs()));
        } else if (e.state === 'entering' && !waitingPaint.has(e.key)) {
          waitingPaint.set(e.key, paint);
          toPromote = true;
        }
      }
      if (toPromote) {
        const cancel = afterPaint(() => {
          paintCancels.delete(cancel);
          for (const [k, p] of waitingPaint) {
            if (p !== paint) continue;
            waitingPaint.delete(k);
            promoted.add(k);
          }
          bump();
        });
        paintCancels.add(cancel);
      }

      if (focused?.isConnected && document.activeElement !== focused && !focused.closest('[inert]')) {
        focused.focus({ preventScroll: true });
      }
    },
  );

  // Set on every row, so a row never inherits the gap of a list it is nested in.
  const gapStyle = () => ({ '--sy-presence-gap': props.gap ? `calc(var(--spacing) * ${props.gap})` : '0px' });
  const classOf = (item: T) => (typeof props.itemClass === 'function' ? props.itemClass(item) : props.itemClass);
  const testIdOf = (e: Entry<T>) => {
    if (e.state === 'leaving') return undefined;
    return typeof props.itemTestId === 'function' ? props.itemTestId(e.item) : props.itemTestId;
  };

  return (
    <For each={snapshot().entries} keyed={(e) => e.key}>
      {(entry) => {
        const item = () => entry().item;
        const index = () => entry().index;
        const key = untrack(() => entry().key);
        const bind = (el: HTMLElement) => {
          nodes.set(key, el);
        };
        // The fade ends the exit: it runs whenever the row was at all visible, while its
        // height may have had nothing to change.
        const onTransitionEnd = (ev: TransitionEvent) => {
          if (ev.target === ev.currentTarget && ev.propertyName === 'opacity' && entry().state === 'leaving') {
            finish(key);
          }
        };
        const flip = () => (entry().state === 'leaving' ? undefined : props.flipId?.(entry().item));
        const inner = <div class="sy-presence-inner">{props.children(item, index)}</div>;
        return props.itemAs === 'div' ? (
          <div
            ref={bind}
            class={['sy-presence-item', classOf(entry().item)]}
            style={gapStyle()}
            data-presence={entry().state}
            data-flip-id={flip()}
            data-testid={testIdOf(entry())}
            onTransitionEnd={onTransitionEnd}
          >
            {inner}
          </div>
        ) : (
          <li
            ref={bind}
            class={['sy-presence-item', classOf(entry().item)]}
            style={gapStyle()}
            data-presence={entry().state}
            data-flip-id={flip()}
            data-testid={testIdOf(entry())}
            onTransitionEnd={onTransitionEnd}
          >
            {inner}
          </li>
        );
      }}
    </For>
  );
}
