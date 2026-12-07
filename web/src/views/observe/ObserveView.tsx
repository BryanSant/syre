import { useInRouter, useNavigate } from '@solidjs/router';
import {
  For,
  Loading,
  Match,
  Show,
  Switch,
  createEffect,
  createMemo,
  createSignal,
  lazy,
} from 'solid-js';
import { useApp } from '../../core/app-context';
import { type WorkItem, isManagedChatItem } from '../../core/state/work-logic';
import { SessionChat } from '../../features/chat/SessionChat';
import { AdoptButton } from '../../features/control/AdoptButton';
import { SessionControls } from '../../features/control/SessionControls';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { ENTER_POP, createFlip } from '../../shared/motion/motion';
import { Popover } from '../../shared/Popover';
import { Tooltip } from '../../shared/Tooltip';
import { ControlLabel } from '../ControlLabel';
import { ItemSpinner } from '../ItemSpinner';
import { usePhoneSignal } from '../media';
import { ObservedTranscript } from '../work/ObservedTranscript';
import {
  OBSERVE_LAYOUTS,
  OBSERVE_SOFT_CAP,
  pageCount,
  pageOf,
  tilesPerPage,
} from './observe.store';

const XtermPane = lazy(() => import('../../features/terminal/XtermPane'));

interface Tile {
  item: WorkItem;
  pinned: boolean;
}

/** Suggestions to fill an empty Observe view: what needs watching first (asking, stale), then queue work. */
export function suggestTiles(
  items: readonly WorkItem[],
  pinned: readonly string[],
  n: number,
): string[] {
  if (n <= 0) return [];
  const rank = (i: WorkItem) =>
    i.control === 'ASKING' ? 0 : i.control === 'STALE' ? 1 : i.column === 'running' ? 2 : 3;
  return items
    .filter((i) => i.live && !i.observed && !pinned.includes(i.id) && i.column !== 'queued')
    .sort((a, b) => rank(a) - rank(b))
    .slice(0, n)
    .map((i) => i.id);
}

/**
 * 5 Observe: live sessions watched on purpose. Pinned tiles in the user's order (they never
 * move on their own) plus suggestions to fill an empty view; up to 9 per page, paged
 * sideways; only the tiles on screen stream. Every tile is interactive: chat tiles have
 * a reply box, terminal tiles are typeable after Take control.
 */
export function ObserveView() {
  const app = useApp();
  const inRouter = useInRouter();
  const routerNavigate = inRouter ? useNavigate() : null;
  const phone = usePhoneSignal();

  /** Suggestions are picked once when Observe opens, so tiles never rearrange on their own. */
  const [suggested, setSuggested] = createSignal<string[] | null>(null);

  const perPage = createMemo(() => tilesPerPage(app.observe.layout()));
  const cols = createMemo(
    () => (OBSERVE_LAYOUTS.find((l) => l.id === app.observe.layout()) ?? OBSERVE_LAYOUTS[1]).cols,
  );
  const rows = createMemo(
    () => (OBSERVE_LAYOUTS.find((l) => l.id === app.observe.layout()) ?? OBSERVE_LAYOUTS[1]).rows,
  );
  const gridCols = createMemo(() => (phone() ? 1 : cols()));
  /** Icon-only controls when tiles are narrow. */
  const compactControls = createMemo(() => gridCols() >= 3);

  const tiles = createMemo<Tile[]>(() => {
    const byId = app.work.byId();
    const pinned = app.observe.pinned();
    const out: Tile[] = pinned
      .filter((id) => byId[id])
      .map((id) => ({ item: byId[id], pinned: true }));
    for (const id of suggested() ?? []) {
      if (byId[id] && !pinned.includes(id)) out.push({ item: byId[id], pinned: false });
    }
    return out;
  });

  const pages = createMemo(() => pageCount(tiles().length, app.observe.layout()));
  const visible = createMemo(() => pageOf(tiles(), app.observe.layout(), app.observe.page()));
  let gridEl: HTMLElement | undefined;
  createFlip({
    host: () => gridEl,
    keys: () => visible().map((t) => t.item.id),
    reset: () => `${app.observe.layout()}:${app.observe.page()}`,
    enter: ENTER_POP,
  });
  const addable = createMemo(() => {
    const on = new Set(tiles().map((t) => t.item.id));
    return app.work
      .items()
      .filter((i) => !on.has(i.id) && (i.live || i.column === 'review'))
      .slice(0, 40);
  });

  // Pick suggestions once the work list has loaded.
  createEffect(
    () => ({
      loaded: app.ui.fleetLoaded(),
      hasSuggested: suggested() !== null,
      items: app.work.items(),
    }),
    ({ loaded, hasSuggested, items }) => {
      if (!loaded || hasSuggested) return;
      const pinned = app.observe.pinned();
      setSuggested(suggestTiles(items, pinned, perPage() - pinned.length));
    },
  );

  // Forget pins whose session is gone.
  createEffect(
    () => ({ loaded: app.ui.fleetLoaded(), byId: app.work.byId() }),
    ({ loaded, byId }) => {
      if (!loaded) return;
      if (Object.keys(byId).length === 0) return;
      app.observe.prune((id) => !!byId[id]);
    },
  );

  // Keep the page in range.
  createEffect(
    () => pages(),
    (n) => {
      if (app.observe.page() > n - 1) app.observe.page.set(n - 1);
    },
  );

  const pinIndex = (id: string) => app.observe.pinned().indexOf(id);

  const go = (delta: number) => {
    app.observe.page.set(Math.min(pages() - 1, Math.max(0, app.observe.page() + delta)));
  };

  const remove = (t: Tile) => {
    if (t.pinned) app.observe.unpin(t.item.id);
    else setSuggested((l) => (l ?? []).filter((id) => id !== t.item.id));
  };

  const openInWork = (it: WorkItem) => {
    const path = `/work/${encodeURIComponent(it.sid)}`;
    if (routerNavigate) routerNavigate(path);
    else app.ui.openInWork(it.sid);
  };

  return (
    <div class="flex flex-col h-full min-h-0">
      <div class="flex flex-wrap items-center gap-2 px-4 pt-3 pb-2 fs-12.5 shrink-0">
        <span class="text-[var(--sy-text-secondary)]" id="sy-observe-layout-label">
          Layout
        </span>
        <div class="inline-flex gap-1" role="group" aria-labelledby="sy-observe-layout-label">
          <For each={OBSERVE_LAYOUTS}>
            {(l) => (
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-soft"
                aria-pressed={app.observe.layout() === l.id ? 'true' : 'false'}
                data-layout={l.id}
                onClick={() => app.observe.setLayout(l.id)}
              >
                {l.label}
              </button>
            )}
          </For>
        </div>

        <Popover
          label="Add a tile"
          role="menu"
          placement="bottom-start"
          panelClass="w-[320px] max-h-[360px] overflow-y-auto"
          triggerClass="sy-btn sy-btn-sm"
          triggerTestId="observe-add"
          trigger={
            <>
              <Icon name="plus" size={12} />
              Add tile
            </>
          }
        >
          <Show
            when={addable().length > 0}
            fallback={
              <p class="px-3 py-2 fs-12 text-[var(--sy-text-muted)]">
                Every session is already on Observe.
              </p>
            }
          >
            <For each={addable()}>
              {(it) => (
                <button
                  type="button"
                  role="menuitem"
                  class="sy-menu-item items-center"
                  onClick={() => app.observe.pin(it.id)}
                >
                  <Icon name={it.sessionKind === 'terminal' ? 'shell' : it.agent} size={13} />
                  <span class="flex-1 min-w-0">
                    <span class="sy-menu-label block truncate">{it.title}</span>
                    <span class="sy-menu-desc block truncate">
                      {displayId(it.sid)} · {it.machine} · {it.status}
                    </span>
                  </span>
                </button>
              )}
            </For>
          </Show>
        </Popover>

        <span class="text-[var(--sy-text-muted)] hidden xl:inline">
          fill: pinned + suggested (asking, not reporting, running)
        </span>
        <span class="ml-auto text-[var(--sy-text-muted)]" data-testid="observe-summary">
          {perPage()} per page · pinned {app.observe.pinned().length}
          <Show when={app.observe.overSoftCap()}>
            <span class="text-[var(--sy-amber)]"> (over {OBSERVE_SOFT_CAP}: hard to watch)</span>
          </Show>{' '}
          · only visible tiles stream
        </span>
        <button
          type="button"
          class="sy-icon-btn sy-icon-btn-sm"
          aria-label="Previous page"
          disabled={app.observe.page() === 0}
          onClick={() => go(-1)}
        >
          <span class="inline-flex rotate-180">
            <Icon name="chevron-right" size={13} />
          </span>
        </button>
        <span
          class="font-mono-ide fs-11.5 text-[var(--sy-text-secondary)]"
          aria-live="polite"
          data-testid="observe-page"
        >
          page {app.observe.page() + 1} / {pages()}
        </span>
        <button
          type="button"
          class="sy-icon-btn sy-icon-btn-sm"
          aria-label="Next page"
          disabled={app.observe.page() >= pages() - 1}
          onClick={() => go(1)}
        >
          <Icon name="chevron-right" size={13} />
        </button>
      </div>

      <Show
        when={tiles().length > 0}
        fallback={
          <div
            class="flex-1 flex flex-col items-center justify-center gap-3 text-center px-6"
            data-testid="observe-empty"
          >
            <p class="max-w-md fs-13 text-[var(--sy-text-secondary)]">
              Nothing to observe yet. Pin sessions from Work or Plan (or Add tile) to watch them
              side by side; tiles stay where you put them.
            </p>
          </div>
        }
      >
        <main
          ref={(el) => {
            gridEl = el;
          }}
          class="relative flex-1 min-h-0 grid gap-3 px-4 pb-4 max-md:overflow-y-auto"
          style={{
            'grid-template-columns': `repeat(${gridCols()}, minmax(0, 1fr))`,
            'grid-template-rows': phone() ? undefined : `repeat(${rows()}, minmax(0, 1fr))`,
            'grid-auto-rows': phone() ? 'minmax(24rem, 1fr)' : undefined,
          }}
          aria-label="Observe"
          data-testid="observe-grid"
        >
          <For each={visible()} keyed={(t) => t.item.id}>
            {(tile) => {
              const item = () => tile().item;
              const isPinned = () => tile().pinned;
              const hasControl = () => app.takeControl.has(item().id);
              const decisionEntry = () => app.decisions.entryFor(item().id);

              return (
                <section
                  data-flip-id={item().id}
                  class={[
                    'flex flex-col min-h-0 min-w-0 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] overflow-hidden',
                    {
                      'ring-1 ring-[var(--sy-amber)]/50':
                        item().control === 'ASKING' || item().stale,
                      'sy-tile-you shadow-[inset_0_0_0_2px_#2f6fd6]': hasControl(),
                    },
                  ]}
                  aria-label={`${item().sid} ${item().title}`}
                  data-tile={item().sid}
                >
                  <header class="flex items-center gap-2 px-3 h-9 max-md:h-auto max-md:flex-wrap max-md:gap-y-0 shrink-0 border-b border-[var(--sy-hairline)] fs-12.5">
                    <ItemSpinner item={item()} size={22} wordless={true} class="shrink-0" />
                    <ControlLabel label={item().control} />
                    <span class="font-mono-ide fs-11 max-md:order-11 text-[var(--sy-text-muted)]">
                      {displayId(item().sid)}
                    </span>
                    <span class="truncate min-w-0 max-md:order-11">
                      {item().sessionKind === 'terminal' ? 'terminal' : item().agent} ·{' '}
                      {item().machine}
                    </span>
                    <span class="flex-1" />
                    <span class="hidden max-md:block basis-full h-0 order-10" aria-hidden="true" />
                    <Show when={decisionEntry()}>
                      {(e) => (
                        <button
                          type="button"
                          class="sy-chip sy-chip-amber !h-[max(1.5rem,var(--sy-hit))] shrink-0"
                          data-testid={`tile-decision-${item().sid}`}
                          onClick={() => app.decisions.open(e().key)}
                        >
                          <Icon name="bell" size={11} />
                          Decision
                        </button>
                      )}
                    </Show>
                    <Switch>
                      <Match when={item().stale}>
                        <span class="text-[var(--sy-amber)] fs-11.5 shrink-0 max-md:order-11">
                          not reporting
                        </span>
                      </Match>
                      <Match when={item().observed}>
                        <Tooltip
                          text={
                            item().observedClient
                              ? `Started in ${item().observedClient}`
                              : 'Started outside Syre'
                          }
                        >
                          <span class="fs-11.5 text-[var(--sy-text-muted)] shrink-0 max-md:order-11">
                            observed{item().observedClient ? ` · ${item().observedClient}` : ''}
                          </span>
                        </Tooltip>
                      </Match>
                      <Match when={!isPinned()}>
                        <span class="fs-11.5 text-[var(--sy-text-muted)] shrink-0 max-md:order-11">
                          suggested
                        </span>
                      </Match>
                    </Switch>
                    <Show
                      when={isPinned()}
                      fallback={
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm !h-[max(1.5rem,var(--sy-hit))]"
                          data-testid={`pin-${item().sid}`}
                          onClick={() => app.observe.pin(item().id)}
                        >
                          Pin
                        </button>
                      }
                    >
                      <button
                        type="button"
                        class="sy-icon-btn sy-icon-btn-sm"
                        aria-label={`Move ${item().sid} earlier`}
                        disabled={pinIndex(item().id) === 0}
                        onClick={() => app.observe.move(item().id, -1)}
                      >
                        <span class="inline-flex rotate-180">
                          <Icon name="chevron-right" size={11} />
                        </span>
                      </button>
                      <button
                        type="button"
                        class="sy-icon-btn sy-icon-btn-sm"
                        aria-label={`Move ${item().sid} later`}
                        disabled={pinIndex(item().id) === app.observe.pinned().length - 1}
                        onClick={() => app.observe.move(item().id, 1)}
                      >
                        <Icon name="chevron-right" size={11} />
                      </button>
                    </Show>
                    <Tooltip text="Open in Work">
                      <button
                        type="button"
                        class="sy-icon-btn sy-icon-btn-sm"
                        aria-label={`Open ${item().sid} in Work`}
                        onClick={() => openInWork(item())}
                      >
                        <Icon name="orchestrator" size={12} />
                      </button>
                    </Tooltip>
                    <button
                      type="button"
                      class="sy-icon-btn sy-icon-btn-sm"
                      aria-label={`Remove ${item().sid} from Observe`}
                      data-testid={`remove-${item().sid}`}
                      onClick={() => remove(tile())}
                    >
                      <Icon name="close" size={11} />
                    </button>
                  </header>

                  <div class="flex-1 min-h-0">
                    <Switch
                      fallback={
                        <Loading
                          fallback={
                            <div
                              class="h-full flex items-center justify-center fs-12 text-[var(--sy-text-muted)]"
                              role="status"
                            >
                              Loading terminal…
                            </div>
                          }
                        >
                          <XtermPane
                            class="block h-full"
                            taskId={item().id}
                            visible={true}
                            bare={true}
                          />
                        </Loading>
                      }
                    >
                      <Match when={item().kind === 'chat'}>
                        <SessionChat
                          class="h-full"
                          chatId={item().id}
                          compact={true}
                          readOnly={isManagedChatItem(item()) && !hasControl()}
                          onTakeControl={() => app.takeControl.set(item().id, true, 'chat')}
                        />
                      </Match>
                      <Match when={item().observed && item().sessionKind !== 'terminal'}>
                        <ObservedTranscript
                          class="block h-full"
                          taskId={item().id}
                          agent={item().agent}
                        />
                      </Match>
                    </Switch>
                  </div>

                  <footer class="flex flex-wrap items-center gap-1 px-2.5 py-1.5 shrink-0 border-t border-[var(--sy-hairline)]">
                    <Show
                      when={!item().observed}
                      fallback={
                        <Show when={item().sessionKind !== 'terminal'}>
                          <AdoptButton
                            taskId={item().id}
                            agent={item().agent}
                            status={item().status}
                            compact={compactControls()}
                          />
                        </Show>
                      }
                    >
                      <SessionControls
                        kind={item().kind}
                        sessionId={item().id}
                        status={item().status}
                        showHold={item().live}
                        compact={compactControls()}
                      />
                    </Show>
                    <Show
                      when={
                        (item().kind === 'task' && item().live && !item().observed) ||
                        isManagedChatItem(item())
                      }
                    >
                      <button
                        type="button"
                        class="sy-btn sy-btn-sm"
                        aria-pressed={hasControl() ? 'true' : 'false'}
                        data-testid={`take-control-${item().sid}`}
                        onClick={() => app.takeControl.toggle(item().id, item().kind)}
                      >
                        <Icon name={hasControl() ? 'unlock' : 'hand'} size={11} />
                        {hasControl() ? 'Hand back' : 'Take control'}
                      </button>
                    </Show>
                    <span class="flex-1" />
                    <span class="truncate max-w-[50%] fs-11 text-[var(--sy-text-muted)]">
                      {item().now}
                    </span>
                  </footer>
                </section>
              );
            }}
          </For>
        </main>
      </Show>
    </div>
  );
}

export default ObserveView;
