import { For, createEffect, createSignal, onSettled, untrack } from 'solid-js';
import type { Accessor } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { LEAVE_MS, animationsEnabled, disarm, rearm } from './motion';

export type PresenceState = 'entering' | 'present' | 'leaving';

interface PresenceEntry<T> {
  key: string;
  item: T;
  state: PresenceState;
}

export interface PresenceListProps<T> {
  /** Current items in display order. */
  each: readonly T[];
  /** Stable unique key per item. */
  keyOf: (item: T) => string;
  /** Changing this value snaps the list to the new items without enter/leave animations (e.g. view switch). */
  reset?: () => unknown;
  /** Wrapper element tag for each row. Default `'li'`. */
  itemAs?: 'li' | 'div';
  /** Optional static or per-item class on the outer presence wrapper. */
  itemClass?: string | ((item: T) => string | undefined);
  /** Optional `data-flip-id` attribute value per item (for pairing with `createFlip` reorders). */
  flipId?: (item: T) => string | undefined;
  /** Optional `data-testid` attribute value per item (stripped automatically when leaving). */
  itemTestId?: string | ((item: T) => string | undefined);
  /** Renders the row content. Receives a reactive accessor for the latest item value. */
  children: (item: Accessor<T>, index: Accessor<number>) => JSX.Element;
}

const UNSET = Symbol('unset');
const EXIT_BUFFER_MS = 60;

/**
 * Keyed list whose rows smoothly resize (`grid-template-rows: 0fr <-> 1fr`) and fade in/out.
 *
 * Designed for high-churn live lists (shells, sub-agents, Work Queue rows, decisions):
 * - Rows present on initial paint appear immediately with no entrance animation.
 * - New rows expand smoothly from 0fr -> 1fr and fade in.
 * - Removed rows stay mounted in place while smoothly collapsing 1fr -> 0fr and fading out,
 *   then unmount. Leaving rows are immediately disarmed (`aria-hidden`, `inert`, stripped
 *   test ids) so focus and tests never collide with them.
 * - Rapid churn (e.g. 10 shells spawning and exiting within 200ms) is natively interruptible:
 *   removing an entering row reverses smoothly from its current height/opacity back to 0fr,
 *   and re-adding a leaving key seamlessly reverses back to `present`.
 * - Under `prefers-reduced-motion: reduce` or jsdom, updates are synchronous with no delay.
 */
export function PresenceList<T>(props: PresenceListProps<T>) {
  const [entries, setEntries] = createSignal<PresenceEntry<T>[]>(
    untrack(() => props.each.map((item) => ({ key: props.keyOf(item), item, state: 'present' }))),
  );

  const nodes = new Map<string, HTMLElement>();
  const leaveTimers = new Map<string, ReturnType<typeof setTimeout>>();
  let armed = false;
  let lastReset: unknown = UNSET;
  let enterRaf1 = 0;
  let enterRaf2 = 0;

  const cancelLeaveTimer = (key: string) => {
    const t = leaveTimers.get(key);
    if (t !== undefined) {
      clearTimeout(t);
      leaveTimers.delete(key);
    }
  };

  const cancelAllTimers = () => {
    for (const t of leaveTimers.values()) clearTimeout(t);
    leaveTimers.clear();
    if (enterRaf1 && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(enterRaf1);
    if (enterRaf2 && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(enterRaf2);
    enterRaf1 = 0;
    enterRaf2 = 0;
  };

  // Arm after initial paint (2 frames) so hydrated lists don't animate on load.
  onSettled(() => {
    if (typeof requestAnimationFrame !== 'function') return () => cancelAllTimers();
    let f2 = 0;
    const f1 = requestAnimationFrame(() => {
      f2 = requestAnimationFrame(() => {
        armed = true;
      });
    });
    return () => {
      cancelAnimationFrame(f1);
      cancelAnimationFrame(f2);
      cancelAllTimers();
    };
  });

  const removeLeavingKey = (key: string) => {
    cancelLeaveTimer(key);
    setEntries((prev) => {
      const idx = prev.findIndex((e) => e.key === key && e.state === 'leaving');
      if (idx === -1) return prev;
      return [...prev.slice(0, idx), ...prev.slice(idx + 1)];
    });
  };

  const scheduleEnterPromote = () => {
    if (typeof requestAnimationFrame !== 'function') {
      setEntries((prev) =>
        prev.some((e) => e.state === 'entering')
          ? prev.map((e) => (e.state === 'entering' ? { ...e, state: 'present' } : e))
          : prev,
      );
      return;
    }
    if (enterRaf1) cancelAnimationFrame(enterRaf1);
    if (enterRaf2) cancelAnimationFrame(enterRaf2);
    enterRaf1 = requestAnimationFrame(() => {
      enterRaf2 = requestAnimationFrame(() => {
        enterRaf1 = 0;
        enterRaf2 = 0;
        setEntries((prev) =>
          prev.some((e) => e.state === 'entering')
            ? prev.map((e) => (e.state === 'entering' ? { ...e, state: 'present' } : e))
            : prev,
        );
      });
    });
  };

  createEffect(
    () => ({
      items: props.each,
      reset: props.reset?.(),
    }),
    ({ items, reset }) => {
      const resetChanged = lastReset !== UNSET && reset !== lastReset;
      lastReset = reset;

      const animate = armed && !resetChanged && animationsEnabled();
      if (!animate) {
        cancelAllTimers();
        setEntries(items.map((item) => ({ key: props.keyOf(item), item, state: 'present' })));
        return;
      }

      const nextByKey = new Map<string, T>();
      const nextOrder: string[] = [];
      for (const item of items) {
        const k = props.keyOf(item);
        if (!nextByKey.has(k)) {
          nextByKey.set(k, item);
          nextOrder.push(k);
        }
      }

      let hasEntering = false;
      const newlyLeaving: string[] = [];
      const resurrected: string[] = [];

      setEntries((prev) => {
        const prevByKey = new Map<string, PresenceEntry<T>>();
        for (const e of prev) prevByKey.set(e.key, e);

        // Preserve relative placement of leaving items near their original neighbors
        // while keeping active items in exact `nextOrder`.
        const result: PresenceEntry<T>[] = [];
        const emitted = new Set<string>();

        // Index leaving items by the key of the next surviving item after them (or null for end).
        const leavingBefore = new Map<string | null, PresenceEntry<T>[]>();
        for (let i = 0; i < prev.length; i++) {
          const e = prev[i];
          if (nextByKey.has(e.key)) continue;
          let anchor: string | null = null;
          for (let j = i + 1; j < prev.length; j++) {
            if (nextByKey.has(prev[j].key)) {
              anchor = prev[j].key;
              break;
            }
          }
          const bucket = leavingBefore.get(anchor) ?? [];
          if (e.state !== 'leaving') {
            newlyLeaving.push(e.key);
            bucket.push({ ...e, state: 'leaving' });
          } else {
            bucket.push(e);
          }
          leavingBefore.set(anchor, bucket);
        }

        const pushLeaving = (anchor: string | null) => {
          const bucket = leavingBefore.get(anchor);
          if (!bucket) return;
          for (const e of bucket) {
            if (!emitted.has(e.key)) {
              emitted.add(e.key);
              result.push(e);
            }
          }
        };

        for (const k of nextOrder) {
          pushLeaving(k);
          const item = nextByKey.get(k)!;
          const old = prevByKey.get(k);
          if (!old) {
            hasEntering = true;
            result.push({ key: k, item, state: 'entering' });
          } else if (old.state === 'leaving') {
            resurrected.push(k);
            result.push({ key: k, item, state: 'present' });
          } else {
            result.push({ key: k, item, state: old.state });
          }
          emitted.add(k);
        }
        pushLeaving(null);

        return result;
      });

      for (const k of resurrected) {
        cancelLeaveTimer(k);
        const node = nodes.get(k);
        if (node) rearm(node);
      }

      for (const k of newlyLeaving) {
        const node = nodes.get(k);
        if (node) disarm(node);
        cancelLeaveTimer(k);
        leaveTimers.set(
          k,
          setTimeout(() => removeLeavingKey(k), LEAVE_MS + EXIT_BUFFER_MS),
        );
      }

      if (hasEntering) scheduleEnterPromote();
    },
  );

  const classFor = (entry: PresenceEntry<T>): string | undefined =>
    typeof props.itemClass === 'function' ? props.itemClass(entry.item) : props.itemClass;

  const testIdFor = (entry: PresenceEntry<T>): string | undefined => {
    if (entry.state === 'leaving') return undefined;
    return typeof props.itemTestId === 'function'
      ? props.itemTestId(entry.item)
      : props.itemTestId;
  };

  const flipIdFor = (entry: PresenceEntry<T>): string | undefined =>
    entry.state === 'leaving' ? undefined : props.flipId?.(entry.item);

  const handleTransitionEnd = (key: string, ev: TransitionEvent) => {
    const node = nodes.get(key);
    if (!node || ev.target !== node || ev.propertyName !== 'grid-template-rows') return;
    removeLeavingKey(key);
  };

  const bindRef = (key: string, el: HTMLElement | undefined) => {
    if (el) nodes.set(key, el);
    else nodes.delete(key);
  };

  return (
    <For each={entries()} keyed={(e) => e.key}>
      {(entry, index) => {
        const itemAccessor: Accessor<T> = () => entry().item;
        const inner = (
          <div class="sy-presence-inner">{props.children(itemAccessor, index)}</div>
        );
        if (props.itemAs === 'div') {
          return (
            <div
              ref={(el) => bindRef(entry().key, el)}
              class={['sy-presence-item', classFor(entry())]}
              data-presence={entry().state}
              data-flip-id={flipIdFor(entry())}
              data-testid={testIdFor(entry())}
              onTransitionEnd={(ev) => handleTransitionEnd(entry().key, ev)}
            >
              {inner}
            </div>
          );
        }
        return (
          <li
            ref={(el) => bindRef(entry().key, el)}
            class={['sy-presence-item', classFor(entry())]}
            data-presence={entry().state}
            data-flip-id={flipIdFor(entry())}
            data-testid={testIdFor(entry())}
            onTransitionEnd={(ev) => handleTransitionEnd(entry().key, ev)}
          >
            {inner}
          </li>
        );
      }}
    </For>
  );
}
