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
 * The keyboard of a WAI-ARIA radio group of `[role="radio"]` buttons, for the group's
 * keydown: the arrow keys, Home and End choose the option they move to (wrapping at the
 * ends) and focus it. `values` are the options' values in the buttons' order.
 */
export function onRadioGroupKey<T>(
  ev: KeyboardEvent & { currentTarget: HTMLElement },
  values: readonly T[],
  current: T | null | undefined,
  choose: (value: T) => void,
): void {
  const radios = [...ev.currentTarget.querySelectorAll<HTMLElement>('[role="radio"]')];
  const from = radios.indexOf(ev.target as HTMLElement);
  const at = from >= 0 ? from : values.indexOf(current as T);
  const next = radioKeyTarget(ev.key, Math.max(0, at), values.length);
  if (next === null) return;
  ev.preventDefault();
  choose(values[next]);
  radios[next]?.focus();
}

/** A radio's tabindex: only the checked option is in the tab order, the first when none is. */
export function radioTabIndex(checked: boolean, index: number, anyChecked: boolean): 0 | -1 {
  return checked || (!anyChecked && index === 0) ? 0 : -1;
}

/**
 * A segmented row of options as a WAI-ARIA radio group: only the checked option is in the
 * tab order (the first when none is), and the arrow keys, Home and End move focus to an
 * option and choose it, wrapping at the ends.
 */
export function SegmentedRadio<T extends string, O extends SegmentedRadioOption<T> = SegmentedRadioOption<T>>(
  props: SegmentedRadioProps<T, O>,
) {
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
      onKeyDown={(ev) =>
        onRadioGroupKey(
          ev,
          props.options.map((o) => o.value),
          props.value,
          props.onChange,
        )
      }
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
            tabindex={radioTabIndex(props.value === opt.value, i(), checkedIndex() >= 0)}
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
