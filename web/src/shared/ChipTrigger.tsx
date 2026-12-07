import { Show, omit } from 'solid-js';
import type { JSX } from '@solidjs/web';

export type ChipTone = 'default' | 'amber' | 'red';

export interface ChipTriggerProps extends JSX.ButtonHTMLAttributes<HTMLButtonElement> {
  tone?: ChipTone;
  /** Render the trailing downward chevron. Default: true. */
  chevron?: boolean;
  children?: JSX.Element;
}

/**
 * Flat pill trigger button with an optional trailing chevron that lifts on hover.
 * Tone `amber` / `red` colors it (e.g. full access, logged out). Compatible with
 * `<Popover triggerAs={ChipTrigger}>` or `<SyPopover.Trigger as={ChipTrigger}>`.
 */
export function ChipTrigger(props: ChipTriggerProps) {
  const rest = omit(props, 'tone', 'chevron', 'class', 'children', 'type');

  return (
    <button
      type={props.type ?? 'button'}
      class={[
        'sy-chip',
        {
          'sy-chip-amber': props.tone === 'amber',
          'sy-chip-red': props.tone === 'red',
        },
        props.class,
      ]}
      {...rest}
    >
      {props.children}
      <Show when={props.chevron ?? true}>
        <svg
          aria-hidden="true"
          width="10"
          height="10"
          viewBox="0 0 10 10"
          fill="none"
          stroke="currentColor"
          stroke-width="1.5"
          class="shrink-0 opacity-70"
        >
          <path d="M2.5 4 5 6.5 7.5 4" stroke-linecap="round" stroke-linejoin="round" />
        </svg>
      </Show>
    </button>
  );
}

export default ChipTrigger;
