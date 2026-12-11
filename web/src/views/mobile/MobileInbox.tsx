import { For, Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import type { DecisionEntry, DecisionGroup as DecisionGroupModel } from '../../core/state/decisions.store';
import type { WorkItem } from '../../core/state/work-logic';
import { useApp } from '../../core/app-context';
import { ActionsTimeline } from '../../features/control/ActionsTimeline';
import { PausedBanner } from '../../features/control/PauseEverything';
import { DecisionGroup } from '../../features/decisions/DecisionGroup';
import { DecisionItem } from '../../features/decisions/DecisionItem';
import { Icon } from '../../shared/Icon';
import { PresenceList } from '../../shared/motion/PresenceList';
import { ItemSpinner } from '../ItemSpinner';
import { inboxContext } from '../session-entry';
import { MobilePause } from './MobilePause';
import './MobileInbox.css';

/**
 * The phone default: watch and answer. Pending decisions, a glance at the queue
 * and reviews, the orchestrator one tap away, and the quiet emergency brake at the bottom.
 * No board, wall or placement editing on a phone.
 */
export function MobileInbox() {
  const app = useApp();
  const [open, setOpen] = createSignal<'working' | 'review' | 'actions' | ''>('');

  const openList = createMemo<WorkItem[]>(() =>
    open() === 'review' ? app.work.reviews() : app.work.live(),
  );

  const fleetLabel = createMemo(() => {
    if (app.control.paused()) return 'FLEET: PAUSED';
    if (app.ui.firstRun()) return 'FLEET: no machines';
    return 'FLEET: RUNNING';
  });

  onSettled(() => {
    const t = setInterval(() => app.decisions.now.set(Date.now()), 30_000);
    return () => clearInterval(t);
  });

  const toggle = (which: 'working' | 'review' | 'actions') => {
    setOpen((cur) => (cur === which ? '' : which));
  };

  /** New session: the inbox knows nothing, so the dialog asks one step per screen. */
  const newSession = () => {
    app.ui.newSession('chat', null, inboxContext());
  };

  const latestTextFor = (it: WorkItem): string => {
    const t = app.agentChat.transcripts()[it.id];
    const last = t?.items[t.items.length - 1];
    return last && last.type === 'assistant' ? last.text : it.now;
  };

  return (
    <div class="flex flex-col h-full min-h-0 overflow-y-auto bg-[var(--sy-bg-canvas)] text-[var(--sy-text)]">
      <header class="flex items-center justify-between px-4 pt-4 pb-2.5 shrink-0">
        <h1 class="m-0 fs-16 font-semibold tracking-tight">syre</h1>
        <span
          class={[
            'font-mono-ide fs-11',
            {
              'text-[var(--sy-violet)]': app.control.paused(),
              'text-[var(--sy-text-muted)]': !app.control.paused(),
            },
          ]}
          data-testid="mobile-fleet-state"
        >
          {fleetLabel()}
        </span>
      </header>
      <PausedBanner />

      <div
        class={[
          'mx-4 mt-1 rounded-[var(--sy-radius-md)] px-3 py-2.5 fs-14',
          {
            'bg-[var(--sy-amber-soft)]': app.decisions.count() > 0,
            'bg-[var(--sy-surface-1)]': app.decisions.count() === 0,
          },
        ]}
        role="status"
        data-testid="mobile-banner"
      >
        <Show
          when={app.decisions.count() > 0}
          fallback={<span class="text-[var(--sy-text-secondary)]">No pending decisions</span>}
        >
          <b>
            ▲ {app.decisions.count()} decision{app.decisions.count() === 1 ? '' : 's'}
          </b>
        </Show>
        <span> · {app.work.counts().working} working</span>
      </div>

      <main class="flex-1 px-4 pb-2">
        <Show when={app.ui.firstRun()}>
          <div class="mt-4 rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] p-4 fs-13.5 leading-relaxed text-[var(--sy-text-secondary)]">
            Syre runs coding agents on your own machines. Add a machine to get started; pending
            decisions land here.
            <button
              type="button"
              class="sy-btn sy-btn-primary w-full h-[44px] mt-3"
              onClick={() => app.ui.openMachines('add')}
            >
              Add a machine
            </button>
          </div>
        </Show>

        <h2
          class="mt-4 mb-1 fs-12 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]"
          id="sy-inbox-decisions"
        >
          Decisions
        </h2>
        <div aria-labelledby="sy-inbox-decisions" role="group" data-testid="mobile-decisions">
          <For
            each={app.decisions.listSections()}
            keyed={(s) => s.label}
            fallback={
              <p class="m-0 py-3 fs-13 text-[var(--sy-text-muted)]">
                When an agent needs a decision, it shows up here.
              </p>
            }
          >
            {(section) => (
              <section data-testid="mobile-decisions-section" data-section={section().label}>
                <h3 class="sy-dec-section px-1">
                  <span class="truncate">{section().label}</span>
                  <span aria-label={`${section().items.length} waiting`}>{section().items.length}</span>
                </h3>
                <ul class="m-0 p-0 list-none space-y-1.5">
                  <For each={section().items} keyed={(it) => it.key}>
                    {(item) => (
                      <li>
                        <Show
                          when={item().kind === 'group' ? (item() as DecisionGroupModel) : undefined}
                          fallback={<DecisionItem entry={(item() as { entry: DecisionEntry }).entry} />}
                        >
                          {(grp) => <DecisionGroup group={grp()} />}
                        </Show>
                      </li>
                    )}
                  </For>
                </ul>
              </section>
            )}
          </For>
          <Show when={app.decisions.confirmBatch().length >= 2}>
            <button
              type="button"
              class="sy-btn sy-btn-soft w-full h-[48px] mt-3"
              data-testid="mobile-batch-open"
              onClick={() => app.decisions.openBatch()}
            >
              Go ahead on all {app.decisions.confirmBatch().length} confirms…
            </button>
          </Show>
        </div>

        <div class="grid grid-cols-2 gap-2 mt-5" role="group" aria-label="More">
          <button
            type="button"
            class="sy-btn sy-btn-soft h-[44px]"
            aria-expanded={open() === 'working' ? 'true' : 'false'}
            data-testid="mobile-working"
            onClick={() => toggle('working')}
          >
            Working {app.work.counts().working}
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-soft h-[44px]"
            aria-expanded={open() === 'review' ? 'true' : 'false'}
            onClick={() => toggle('review')}
          >
            Review {app.work.counts().review}
          </button>
          <a
            class="sy-btn sy-btn-soft h-[44px] no-underline"
            href="/inbox/ship"
            data-testid="mobile-ship-link"
          >
            Ship
          </a>
          <a
            class="sy-btn sy-btn-soft h-[44px] no-underline"
            href="/inbox/fleet"
            data-testid="mobile-fleet-link"
          >
            Fleet
          </a>
          <button
            type="button"
            class="sy-btn sy-btn-soft h-[44px] col-span-2"
            aria-expanded={open() === 'actions' ? 'true' : 'false'}
            onClick={() => toggle('actions')}
          >
            Actions
          </button>
        </div>

        <Switch>
          <Match when={open() === 'working' || open() === 'review'}>
            <ul
              class="m-0 mt-3 p-0 list-none"
              aria-label={open() === 'working' ? 'Working' : 'Review'}
            >
              <Show when={openList().length === 0}>
                <li class="py-3 fs-13 text-[var(--sy-text-muted)]">Nothing here.</li>
              </Show>
              <PresenceList each={openList()} keyOf={(it) => it.id} reset={() => open()}>
                {(it) => {
                  const nowLine = createMemo(() => latestTextFor(it()));
                  return (
                    <a
                      class="sy-inbox-row no-underline text-inherit"
                      href={`/inbox/${encodeURIComponent(it().sid)}`}
                      data-work-item={it().sid}
                    >
                      <ItemSpinner item={it()} size={28} wordless />
                      <span class="flex-1 min-w-0">
                        <span class="block truncate">{it().title}</span>
                        <span
                          class="block truncate fs-12.5 text-[var(--sy-text-secondary)]"
                          data-testid={
                            open() === 'working' ? `session-stream-${it().id}` : undefined
                          }
                        >
                          {app.work.spinnerById()[it().id]?.word} · {it().agent} · {it().machine}{' '}
                          · {nowLine()}
                        </span>
                      </span>
                      <Icon name="chevron-right" size={14} />
                    </a>
                  );
                }}
              </PresenceList>
            </ul>
          </Match>
          <Match when={open() === 'actions'}>
            <div class="mt-3">
              <ActionsTimeline limit={12} />
            </div>
          </Match>
        </Switch>

        <Show when={open() !== 'working' && app.work.live().length > 0}>
          <div class="sy-sr-only" aria-hidden="true">
            <For each={app.work.live()}>
              {(it) => {
                const nowLine = createMemo(() => latestTextFor(it));
                return <span data-testid={`session-stream-${it.id}`}>{nowLine()}</span>;
              }}
            </For>
          </div>
        </Show>
      </main>

      <div class="px-4 pt-3 pb-2 shrink-0 flex gap-2">
        <Show when={!app.ui.firstRun()}>
          <button
            type="button"
            class="sy-btn sy-btn-soft h-[44px] shrink-0"
            data-testid="mobile-new-session"
            onClick={newSession}
          >
            <Icon name="plus" size={14} />
            New session
          </button>
        </Show>
        <a
          class="sy-btn sy-btn-soft flex-1 min-w-0 h-[44px] no-underline"
          href="/work"
          data-testid="mobile-orchestrator"
        >
          Tell the orchestrator…
        </a>
      </div>
      <div class="px-4 pb-4 shrink-0 text-center">
        <Show when={!app.ui.firstRun()}>
          <MobilePause />
        </Show>
      </div>
    </div>
  );
}

export default MobileInbox;
