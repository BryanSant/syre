import type { JSX } from '@solidjs/web';
import { For } from 'solid-js';
import { Icon } from './Icon';

export interface SegmentedRadioOption<T extends string> {
  value: T;
  label: string;
  icon?: string;
}

export interface SegmentedRadioProps<T extends string, O extends SegmentedRadioOption<T>> {
  options: ReadonlyArray<O>;
  value: T;
  onChange: (value: T) => void;
  /** The id of the element that names the group. */
  labelledBy: string;
  class?: string;
  'data-testid'?: string;
  /** Drawn before an option's label, after its icon (a color swatch, say). */
  lead?: (option: O) => JSX.Element;
}

/** The option index an arrow, Home or End key moves to from index i of n, or null for other keys. */
export function radioKeyTarget(key: string, i: number, n: number): number | null {
  switch (key) {
    case 'ArrowRight':
    case 'ArrowDown':
      return (i + 1) % n;
    case 'ArrowLeft':
    case 'ArrowUp':
      return (i - 1 + n) % n;
    case 'Home':
      return 0;
    case 'End':
      return n - 1;
    default:
      return null;
  }
}

/**
 * A segmented row of options as a WAI-ARIA radio group: only the checked option is in the
 * tab order (the first when none is), and the arrow keys, Home and End move focus to an
 * option and choose it, wrapping at the ends.
 */
export function SegmentedRadio<T extends string, O extends SegmentedRadioOption<T> = SegmentedRadioOption<T>>(
  props: SegmentedRadioProps<T, O>,
) {
  const onKeyDown = (ev: KeyboardEvent & { currentTarget: HTMLDivElement }) => {
    const radios = [...ev.currentTarget.querySelectorAll<HTMLElement>('[role="radio"]')];
    const from = radios.indexOf(ev.target as HTMLElement);
    const at = from >= 0 ? from : props.options.findIndex((o) => o.value === props.value);
    const next = radioKeyTarget(ev.key, Math.max(0, at), props.options.length);
    if (next === null) return;
    ev.preventDefault();
    props.onChange(props.options[next].value);
    radios[next]?.focus();
  };

  const checkedIndex = () => props.options.findIndex((o) => o.value === props.value);

  return (
    <div
      role="radiogroup"
      aria-labelledby={props.labelledBy}
      class={[
        'inline-flex items-center gap-0.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-well)] p-1',
        props.class,
      ]}
      data-testid={props['data-testid']}
      onKeyDown={onKeyDown}
    >
      <For each={props.options}>
        {(opt, i) => (
          <button
            type="button"
            role="radio"
            class={[
              'sy-hit inline-flex items-center gap-1.5 rounded-[var(--sy-radius-sm)] px-3 py-1.5 fs-12 font-medium cursor-pointer transition-colors',
              {
                'bg-[var(--sy-surface-2)] text-[var(--sy-text)] shadow-[var(--sy-shadow-raised)]':
                  props.value === opt.value,
                'text-[var(--sy-text-secondary)] hover:text-[var(--sy-text)] hover:bg-[var(--sy-raised)]':
                  props.value !== opt.value,
              },
            ]}
            aria-checked={props.value === opt.value ? 'true' : 'false'}
            tabindex={props.value === opt.value || (checkedIndex() < 0 && i() === 0) ? 0 : -1}
            data-option={opt.value}
            onClick={() => props.onChange(opt.value)}
          >
            {opt.icon ? <Icon name={opt.icon} size={13} /> : null}
            {props.lead?.(opt)}
            <span>{opt.label}</span>
          </button>
        )}
      </For>
    </div>
  );
}
