import { omit } from 'solid-js';
import type { JSX } from '@solidjs/web';

export interface DisclosureChevronProps {
  /** Turns the chevron down. */
  open: boolean;
}

/**
 * The expand/collapse chevron: points right while shut and turns down when open, on the
 * motion tokens, so it turns at once under reduced motion. styles.css draws it
 * (`.sy-disclosure-chevron`), with the same rule that draws a `<summary>`'s, so every
 * disclosure in the app has the same one. Decorative: the control around it carries
 * `aria-expanded` and the accessible name. Use it through `DisclosureButton`.
 */
export function DisclosureChevron(props: DisclosureChevronProps) {
  return (
    <span
      class="sy-disclosure-chevron"
      data-open={props.open ? 'true' : undefined}
      aria-hidden="true"
      data-testid="disclosure-chevron"
    />
  );
}

export interface DisclosureButtonProps
  extends Omit<JSX.ButtonHTMLAttributes<HTMLButtonElement>, 'type' | 'aria-expanded' | 'children'> {
  /** Whether the region this button shows and hides is open. */
  expanded: boolean;
  /** The id of the region it shows and hides, when the region has one. */
  'aria-controls'?: string;
  /** What follows the chevron. Without visible text, give the button an `aria-label`. */
  children?: JSX.Element;
}

/**
 * A button that shows and hides a region: a real `<button type="button">` (so Enter and
 * Space work and it takes focus, with the focus fill), with `aria-expanded` and a leading
 * `DisclosureChevron`. Its accessible name is its text or `aria-label`, and says what it
 * toggles rather than "Show"/"Hide": `aria-expanded` gives the state. It is at least the
 * 24px target (more on touch screens). Every other attribute goes to the button.
 *
 * A disclosure that keeps its own open state and needs no animation is a `<details>`:
 * styles.css gives its `<summary>` the same chevron and target.
 */
export function DisclosureButton(props: DisclosureButtonProps) {
  const rest = omit(props, 'expanded', 'children', 'class');
  return (
    <button
      type="button"
      {...rest}
      class={['sy-disclosure sy-focusable', props.class]}
      aria-expanded={props.expanded ? 'true' : 'false'}
    >
      <DisclosureChevron open={props.expanded} />
      {props.children}
    </button>
  );
}
