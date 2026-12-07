import {
  For,
  Show,
  createEffect,
  createMemo,
  createSignal,
  createUniqueId,
  untrack,
} from 'solid-js';
import type { AgentModel } from '../../../core/models/agent-chat.models';
import { ChipTrigger } from '../../../shared/ChipTrigger';
import { Icon } from '../../../shared/Icon';
import { KPopover } from '../../../shared/Popover';
import { Tooltip } from '../../../shared/Tooltip';
import { effortsFor, filterModels, modelTriggerText } from './composer-logic';

export interface ModelPickerProps {
  models?: readonly AgentModel[];
  selectedId?: string;
  effort?: string;
  disabled?: boolean;
  onModelChange?: (modelId: string) => void;
  onEffortChange?: (effortId: string) => void;
}

/**
 * "Sonnet 5.5 Med" trigger and a popover with model search, a list with descriptions,
 * and an effort segment showing only the levels the selected model supports.
 */
export function ModelPicker(props: ModelPickerProps) {
  const [open, setOpen] = createSignal(false);
  const [query, setQuery] = createSignal('');
  const [active, setActive] = createSignal(0);
  const uid = createUniqueId();
  const listId = `sy-model-list-${uid}`;
  const effortLabelId = `sy-effort-label-${uid}`;
  let searchEl: HTMLInputElement | undefined;

  const models = () => props.models ?? [];
  const selectedId = () => props.selectedId ?? '';
  const effort = () => props.effort ?? '';

  const current = createMemo(() => models().find((m) => m.id === selectedId()) ?? null);
  const trigger = createMemo(() => modelTriggerText(current(), effort()));
  const filtered = createMemo(() => filterModels([...models()], query()));
  const efforts = createMemo(() => effortsFor(current()));
  const optionId = (i: number) => `sy-model-opt-${uid}-${i}`;
  const activeId = createMemo(() => (filtered().length ? optionId(active()) : undefined));

  createEffect(
    () => open(),
    (isOpen) => {
      if (!isOpen) return;
      setQuery('');
      const idx = untrack(() => models().findIndex((m) => m.id === selectedId()));
      setActive(Math.max(0, idx));
      queueMicrotask(() => searchEl?.focus({ preventScroll: true }));
    },
  );

  const scrollActive = () => {
    queueMicrotask(() =>
      document.getElementById(optionId(untrack(() => active())))?.scrollIntoView?.({
        block: 'nearest',
      }),
    );
  };

  const pick = (m: AgentModel) => {
    props.onModelChange?.(m.id);
    if (effortsFor(m).length === 0) setOpen(false);
  };

  const onSearchKeyDown = (ev: KeyboardEvent) => {
    const n = filtered().length;
    if (ev.key === 'ArrowDown' && n) {
      ev.preventDefault();
      setActive((i) => (i + 1) % n);
      scrollActive();
    } else if (ev.key === 'ArrowUp' && n) {
      ev.preventDefault();
      setActive((i) => (i - 1 + n) % n);
      scrollActive();
    } else if (ev.key === 'Enter') {
      ev.preventDefault();
      const m = filtered()[active()];
      if (m) pick(m);
    }
  };

  const onEffortKeyDown = (ev: KeyboardEvent) => {
    const list = efforts();
    if (!list.length || (ev.key !== 'ArrowLeft' && ev.key !== 'ArrowRight')) return;
    ev.preventDefault();
    const idx = Math.max(
      0,
      list.findIndex((e) => e.id === effort()),
    );
    const next =
      ev.key === 'ArrowRight' ? Math.min(list.length - 1, idx + 1) : Math.max(0, idx - 1);
    props.onEffortChange?.(list[next].id);
    const group = ev.currentTarget as HTMLElement;
    queueMicrotask(() =>
      group.querySelector<HTMLElement>(`[data-effort="${list[next].id}"]`)?.focus(),
    );
  };

  return (
    <KPopover
      open={open()}
      onOpenChange={(next) => setOpen(next)}
      placement="top-end"
      gutter={8}
    >
      <Tooltip text={trigger().tooltip} disabled={open()}>
        <KPopover.Trigger
          as={ChipTrigger}
          data-testid="model-trigger"
          disabled={props.disabled || models().length === 0}
          aria-label={`${trigger().label}, model and effort`}
        >
          <span class="max-w-[170px] truncate text-[var(--sy-text)]">{trigger().label}</span>
        </KPopover.Trigger>
      </Tooltip>

      <KPopover.Portal>
        <KPopover.Content
          data-kb-top-layer=""
          role="dialog"
          aria-label="Model and effort"
          class="sy-menu sy-menu-up z-50 outline-none w-[340px] max-w-[calc(100vw-16px)] !p-0"
          onOpenAutoFocus={(ev) => {
            if (searchEl) {
              ev.preventDefault();
              searchEl.focus({ preventScroll: true });
            }
          }}
        >
          <div class="p-2 pb-1">
            <div class="flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-2.5 h-8">
              <Icon name="search" size={13} class="text-[var(--sy-text-muted)]" />
              <input
                ref={(el) => {
                  searchEl = el;
                }}
                type="text"
                role="combobox"
                data-testid="model-search"
                aria-label="Search models"
                aria-autocomplete="list"
                aria-controls={listId}
                aria-expanded="true"
                aria-activedescendant={activeId()}
                placeholder="Search models..."
                class="flex-1 min-w-0 bg-transparent fs-12.5 text-[var(--sy-text)] placeholder-[var(--sy-field-placeholder)] outline-none"
                value={query()}
                onInput={(ev) => {
                  setQuery(ev.currentTarget.value);
                  setActive(0);
                }}
                onKeyDown={onSearchKeyDown}
              />
            </div>
          </div>

          <div
            id={listId}
            role="listbox"
            aria-label="Models"
            class="max-h-[260px] overflow-y-auto px-1.5 pb-1.5"
          >
            <For
              each={filtered()}
              keyed={(m) => m.id}
              fallback={
                <div class="px-3 py-4 text-center fs-12 text-[var(--sy-text-muted)]">
                  No models match &ldquo;{query()}&rdquo;
                </div>
              }
            >
              {(m, i) => (
                <div
                  role="option"
                  id={optionId(i())}
                  aria-selected={m().id === selectedId() ? 'true' : 'false'}
                  data-model={m().id}
                  class={['sy-menu-item items-center', { 'sy-active': i() === active() }]}
                  onMouseEnter={() => setActive(i())}
                  onClick={() => pick(m())}
                >
                  <span class="flex-1 min-w-0">
                    <span class="sy-menu-label block truncate">{m().display_name}</span>
                    <Show when={m().description}>
                      {(desc) => <span class="sy-menu-desc block truncate">{desc()}</span>}
                    </Show>
                  </span>
                  <span class="w-3.5 shrink-0">
                    <Show when={m().id === selectedId()}>
                      <Icon name="check" size={14} />
                    </Show>
                  </span>
                </div>
              )}
            </For>
          </div>

          <Show when={efforts().length > 0}>
            <div
              class="flex items-center gap-2 px-3 py-2.5 border-t border-[var(--sy-hairline)]"
              data-testid="effort-row"
            >
              <span class="fs-11.5 text-[var(--sy-text-muted)] shrink-0" id={effortLabelId}>
                Effort
              </span>
              <div
                role="radiogroup"
                aria-labelledby={effortLabelId}
                class="flex flex-1 flex-wrap gap-0.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-0.5"
                onKeyDown={onEffortKeyDown}
              >
                <For each={efforts()} keyed={(e) => e.id}>
                  {(e, i) => (
                    <button
                      type="button"
                      role="radio"
                      class={[
                        'sy-hit flex-1 min-w-[max(40px,var(--sy-hit))] rounded-[6px] px-1.5 py-1 fs-11.5 transition-colors cursor-pointer outline-none focus-visible:bg-[var(--sy-focus-bg)]',
                        e().id === effort()
                          ? 'bg-[var(--sy-raised-strong)] text-[var(--sy-text)] font-semibold'
                          : 'text-[var(--sy-text-secondary)]',
                      ]}
                      aria-checked={e().id === effort() ? 'true' : 'false'}
                      tabindex={e().id === effort() || (!effort() && i() === 0) ? 0 : -1}
                      aria-label={e().label}
                      data-effort={e().id}
                      onClick={() => props.onEffortChange?.(e().id)}
                    >
                      {e().short || e().label}
                    </button>
                  )}
                </For>
              </div>
            </div>
          </Show>
        </KPopover.Content>
      </KPopover.Portal>
    </KPopover>
  );
}

export default ModelPicker;
