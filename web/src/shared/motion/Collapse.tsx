import { createMemo } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { PresenceList } from './PresenceList';

export interface CollapseProps {
  /** Whether the region is open. */
  open: boolean;
  /** Classes on the region's outer element (layout: `shrink-0` and the like). */
  class?: string;
  children?: JSX.Element;
}

const OPEN = ['open'] as const;
const SHUT = [] as const;

/**
 * A region that grows open and shrinks shut in place, and is not in the DOM while shut: a
 * `<PresenceList>` of one row, so it behaves as a list row does. It opens at once on first
 * paint, reverses from where it is when toggled mid-way, is inert and hidden from assistive
 * technology while it shuts, and is instant under reduced motion.
 *
 * Its children are created when it opens and disposed once it has shut. What they show
 * while it shuts is up to them: a region whose content is the reason it is open (a banner's
 * text) should keep showing the last content until it is gone.
 */
export function Collapse(props: CollapseProps) {
  // A memo, so an update that leaves `open` as it was (a poll) changes nothing.
  const rows = createMemo(() => (props.open ? OPEN : SHUT));
  return (
    <PresenceList each={rows()} keyOf={(k) => k} itemAs="div" itemClass={props.class}>
      {() => props.children}
    </PresenceList>
  );
}
