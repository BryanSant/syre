import { For, Show, createMemo, createSignal } from 'solid-js';
import './LabelChips.css';

let nextListId = 0;

export interface LabelChipsProps {
  labels?: readonly string[];
  editable?: boolean;
  /** Labels already in use elsewhere, offered as type-ahead. */
  suggestions?: readonly string[];
  busy?: boolean;
  onAdd?: (label: string) => void;
  onRemove?: (label: string) => void;
  class?: string;
}

/**
 * A machine's operator labels as chips. With `editable`, each chip has a remove
 * button and "+ Label" opens a field with type-ahead over labels already in use.
 */
export function LabelChips(props: LabelChipsProps) {
  const [adding, setAdding] = createSignal(false);
  const [draft, setDraft] = createSignal('');
  const listId = `sy-labels-${nextListId++}`;
  let fieldEl: HTMLInputElement | undefined;

  const labels = createMemo(() => props.labels ?? []);
  const offered = createMemo(() => {
    const have = new Set(labels().map((l) => l.toLowerCase()));
    return (props.suggestions ?? []).filter((s) => !have.has(s.toLowerCase()));
  });

  const open = () => {
    setDraft('');
    setAdding(true);
    queueMicrotask(() => fieldEl?.focus());
  };

  const commit = () => {
    if (!adding()) return;
    const l = draft().trim().replace(/\s+/g, ' ');
    setAdding(false);
    if (l && !labels().some((x) => x.toLowerCase() === l.toLowerCase())) {
      props.onAdd?.(l);
    }
  };

  const cancel = () => {
    setAdding(false);
  };

  return (
    <span class={['inline-flex flex-wrap items-center gap-1 min-w-0', props.class]}>
      <For each={labels()}>
        {(l) => (
          <span class="sy-label-chip" data-testid="machine-label-chip">
            <span class="truncate max-w-[140px]" data-testid="machine-label">
              {l}
            </span>
            <Show when={props.editable}>
              <button
                type="button"
                class="sy-label-x"
                aria-label={`Remove label ${l}`}
                data-testid={`remove-label-${l}`}
                disabled={props.busy}
                onClick={(ev) => {
                  ev.stopPropagation();
                  props.onRemove?.(l);
                }}
              >
                ×
              </button>
            </Show>
          </span>
        )}
      </For>

      <Show when={props.editable}>
        <Show
          when={adding()}
          fallback={
            <button
              type="button"
              class="sy-label-add"
              data-testid="add-label"
              disabled={props.busy}
              onClick={(ev) => {
                ev.stopPropagation();
                open();
              }}
            >
              + Label
            </button>
          }
        >
          <input
            ref={(el) => {
              fieldEl = el;
            }}
            type="text"
            class="sy-field sy-field-sm w-[150px]"
            data-testid="label-input"
            aria-label="New label"
            maxlength={40}
            list={listId}
            value={draft()}
            onInput={(ev) => setDraft(ev.currentTarget.value)}
            onClick={(ev) => ev.stopPropagation()}
            onKeyDown={(ev) => {
              if (ev.key === 'Enter') {
                ev.preventDefault();
                commit();
              } else if (ev.key === 'Escape') {
                ev.stopPropagation();
                cancel();
              }
            }}
            onBlur={commit}
          />
          <datalist id={listId}>
            <For each={offered()}>
              {(s) => <option value={s} />}
            </For>
          </datalist>
        </Show>
      </Show>
    </span>
  );
}

export default LabelChips;
