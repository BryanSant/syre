import { createMemo, untrack } from 'solid-js';
import type { Accessor } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { PresenceList } from './PresenceList';

/** What a truthy `when` can be: the value the region's children get. */
type Shown<T> = Exclude<T, false | null | undefined | 0 | ''>;

export interface CollapseProps<T> {
  /**
   * Opens the region while truthy. The children get its value, and while the region
   * shuts they keep the last truthy one: give it the region's content (a row's children,
   * a section's entries), not just `entries.length > 0`, so the region shrinks out with
   * that content still showing instead of an emptied box.
   */
  when: T | undefined | null | false;
  /** Classes on the region's outer element (layout: `shrink-0` and the like). */
  class?: string;
  children?: JSX.Element | ((value: Accessor<Shown<T>>) => JSX.Element);
}

/**
 * A region that grows open and shrinks shut in place, and is not in the DOM while shut: a
 * `<PresenceList>` of one row whose item is `when`'s value, so it behaves as a list row
 * does. It opens at once on first paint, reverses from where it is when toggled mid-way,
 * is inert and hidden from assistive technology while it shuts, and is instant under
 * reduced motion.
 *
 * Its children are created when it opens and disposed once it has shut. While it shuts,
 * a function child still gets the last value it was open with (as a leaving list row keeps
 * its item), so content derived from the value stays as it was; a region whose `when` and
 * content come from the same list closes with that content visible, once, instead of the
 * content emptying first and an empty box shrinking after.
 */
export function Collapse<T>(props: CollapseProps<T>) {
  // A memo that keeps its array while the value is the same, so an update that leaves
  // `when` as it was (a poll) changes nothing.
  const rows = createMemo<readonly Shown<T>[]>((prev) => {
    const v = props.when as Shown<T> | undefined | null | false | 0 | '';
    if (!v) return [];
    return prev?.[0] === v ? prev : [v];
  });
  return (
    <PresenceList each={rows()} keyOf={() => 'open'} itemAs="div" itemClass={props.class}>
      {(value) => {
        const child = props.children;
        return typeof child === 'function' && child.length > 0
          ? untrack(() => (child as (value: Accessor<Shown<T>>) => JSX.Element)(value))
          : (child as JSX.Element);
      }}
    </PresenceList>
  );
}
