import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { AGENT_MARKS } from '../../shared/agent-marks';
import { displayId } from '../../shared/DisplayId';
import { timeAgo } from '../../shared/duration';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { agentDisplayName, osMarkIcon } from '../../shared/spinner-logic';
import { onTabListKeyDown } from '../../shared/tablist-keys';
import {
  SCOREBOARD_CATEGORIES,
  type ScoreboardCategory,
  type ScoreboardItem,
  type StoryTotals,
} from './pipeline-logic';
import './ScoreboardDialog.css';

export interface ScoreboardDialogProps {
  group: StoryTotals;
  initialCategory?: ScoreboardCategory;
  now: number;
  onClose: () => void;
  onSelectItem: (item: ScoreboardItem) => void;
}

/**
 * 24-hour sliding-window Scoreboard modal opened from a Queue project/machine
 * category badge. Lists every session in each state with details and relative timestamps.
 */
export function ScoreboardDialog(props: ScoreboardDialogProps) {
  const [activeCategory, setActiveCategory] = createSignal<ScoreboardCategory>('done');

  createEffect(
    () => props.initialCategory ?? 'done',
    (cat) => {
      setActiveCategory(cat);
    },
  );

  const items = createMemo<ScoreboardItem[]>(
    () => props.group.scoreboard[activeCategory()] ?? [],
  );
  const activeLabel = createMemo(
    () => SCOREBOARD_CATEGORIES.find((c) => c.id === activeCategory())?.label ?? '',
  );

  const countFor = (cat: ScoreboardCategory): number => props.group.counts[cat] ?? 0;
  const formatCount = (n: number): string => n.toLocaleString('en-US');
  const relativeAge = (atMs: number): string => timeAgo(atMs, props.now);
  const osIcon = (it: ScoreboardItem): string => osMarkIcon(it.os);
  const agentLabel = (it: ScoreboardItem): string => {
    if (!it.agent) return '';
    return AGENT_MARKS[it.agent] ? agentDisplayName(it.agent) : it.agent;
  };

  return (
    <ModalDialog
      open={true}
      onOpenChange={(open) => {
        if (!open) props.onClose();
      }}
      labelledBy="sy-scoreboard-title"
      panelClass="w-[min(640px,94vw)] max-h-[82vh] flex flex-col overflow-hidden"
    >
      <header
        data-dialog-header=""
        class="flex items-center justify-between gap-3 px-4 py-3 border-b border-[var(--sy-hairline)] shrink-0"
      >
        <div class="flex items-center gap-2 min-w-0">
          <h2 id="sy-scoreboard-title" class="m-0 fs-14 font-semibold text-[var(--sy-text)] truncate">
            {props.group.name} · Scoreboard
          </h2>
          <span class="sy-sb-window shrink-0" data-testid="scoreboard-window">
            Last 24 hours
          </span>
        </div>
        <button
          type="button"
          class="sy-focusable sy-icon-btn sy-icon-btn-sm shrink-0"
          aria-label="Close scoreboard"
          data-testid="scoreboard-close"
          onClick={() => props.onClose()}
        >
          <Icon name="x" size={14} />
        </button>
      </header>

      <div
        class="px-4 pt-3 pb-2 border-b border-[var(--sy-hairline)] shrink-0"
        role="tablist"
        aria-label="Scoreboard categories"
        onKeyDown={onTabListKeyDown}
        data-testid="scoreboard-tabs"
      >
        <div class="grid grid-cols-5 gap-1.5">
          <For each={SCOREBOARD_CATEGORIES}>
            {(cat) => {
              const count = () => countFor(cat.id);
              return (
                <button
                  type="button"
                  role="tab"
                  class={[
                    'sy-focusable sy-sb-tab',
                    `sy-sb-cat-${cat.id}`,
                    {
                      'sy-sb-tab-active': activeCategory() === cat.id,
                      'sy-sb-tab-zero': count() === 0,
                    },
                  ]}
                  aria-selected={activeCategory() === cat.id ? 'true' : 'false'}
                  tabindex={activeCategory() === cat.id ? 0 : -1}
                  data-scoreboard-tab={cat.id}
                  onClick={() => setActiveCategory(cat.id)}
                >
                  <span class="truncate">{cat.label}</span>
                  <span class="sy-sb-tab-count font-mono-ide">{formatCount(count())}</span>
                </button>
              );
            }}
          </For>
        </div>
      </div>

      <div
        class="flex-1 min-h-0 overflow-y-auto px-4 py-3"
        role="tabpanel"
        data-testid="scoreboard-list"
      >
        <Show
          when={items().length > 0}
          fallback={
            <p
              class="m-0 py-8 text-center fs-12.5 text-[var(--sy-text-muted)]"
              data-testid="scoreboard-empty"
            >
              No {activeLabel().toLowerCase()} items in the last 24 hours.
            </p>
          }
        >
          <ul class="m-0 p-0 list-none flex flex-col gap-1.5">
            <For each={items()}>
              {(it) => (
                <li>
                  <button
                    type="button"
                    class="sy-focusable sy-sb-row"
                    disabled={!it.item}
                    data-scoreboard-item={it.id}
                    onClick={() => {
                      if (it.item) props.onSelectItem(it);
                    }}
                  >
                    <span class={['sy-sb-dot', `sy-sb-dot-${it.category}`]} aria-hidden="true" />
                    <span class="flex-1 min-w-0 flex flex-col gap-0.5">
                      <span class="flex items-baseline justify-between gap-2 min-w-0">
                        <span
                          class={['fs-13 font-medium text-[var(--sy-text)] truncate', { italic: it.untitled }]}
                        >
                          {it.title}
                        </span>
                        <span
                          class="fs-11 text-[var(--sy-text-muted)] shrink-0 font-mono-ide"
                          data-testid="scoreboard-age"
                        >
                          {relativeAge(it.atMs)}
                        </span>
                      </span>
                      <span class="flex items-center gap-1.5 fs-11 text-[var(--sy-text-muted)] min-w-0 truncate">
                        <Show when={osIcon(it)}>
                          {(os) => <Icon name={os()} size={12} class="shrink-0 opacity-80" />}
                        </Show>
                        <Show when={agentLabel(it)}>
                          {(ag) => <span>{ag()}</span>}
                        </Show>
                        <Show when={it.machine}>
                          <span>· {it.machine}</span>
                        </Show>
                        <Show when={it.sid}>
                          <span class="font-mono-ide">· {displayId(it.sid)}</span>
                        </Show>
                      </span>
                      <Show when={it.detail}>
                        <span class="fs-11.5 text-[var(--sy-text-secondary)] sy-sb-detail">
                          {it.detail}
                        </span>
                      </Show>
                    </span>
                  </button>
                </li>
              )}
            </For>
          </ul>
        </Show>
      </div>
    </ModalDialog>
  );
}

export default ScoreboardDialog;
