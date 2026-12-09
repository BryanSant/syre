import { Show, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import { ActionsTimeline } from '../../features/control/ActionsTimeline';
import { DecisionGroup } from '../../features/decisions/DecisionGroup';
import { DecisionItem } from '../../features/decisions/DecisionItem';
import { Icon } from '../../shared/Icon';
import { Collapse } from '../../shared/motion/Collapse';
import { createFlip } from '../../shared/motion/motion';
import { PresenceList } from '../../shared/motion/PresenceList';
import { Tooltip } from '../../shared/Tooltip';

export interface DecisionsRailProps {
  class?: string;
}

/**
 * Work's right rail, the unified Decisions queue on the page: every question, permission prompt,
 * agent request, override request, veto awaiting acknowledgement, and review segmented by
 * ownership (Auto-deciding / Auto-approving, Waiting on you, and recent Decided receipts), each
 * opening the Decisions dialog. Below: the holds the user placed and Actions.
 */
export function DecisionsRail(props: DecisionsRailProps) {
  const app = useApp();

  onSettled(() => {
    // Keep "blocked 12m", grace countdown bars, and escalation current while the rail is on
    // screen; a hidden tab skips the ticks and catches up when it shows again.
    const tick = () => {
      if (document.visibilityState !== 'hidden' && app.decisions.count() > 0) {
        app.decisions.now.set(Date.now());
      }
    };
    const timer = setInterval(tick, 1_000);
    document.addEventListener('visibilitychange', tick);
    return () => {
      clearInterval(timer);
      document.removeEventListener('visibilitychange', tick);
    };
  });

  // A decision glides as it moves between the segments (waiting, decided); PresenceList
  // handles smooth height+fade enter and exit.
  let railEl: HTMLDivElement | undefined;
  createFlip({
    host: () => railEl,
    keys: () => [
      ...app.decisions.autoDecidingEntries().map((it) => `d:${it.key}`),
      ...app.decisions.waitingEntries().map((it) => `d:${it.key}`),
      ...app.decisions.recentDecided().map((e) => `d:${e.key}`),
      ...app.decisions.holds().map((h) => `hold:${h.sid}`),
    ],
    enter: false,
    leave: false,
  });

  return (
    <div class={['flex flex-col min-h-0', props.class]}>
      <div class="flex items-center justify-between gap-2 px-4 pt-3 pb-1 shrink-0">
        <h2
          id="sy-decisions-heading"
          class={[
            'm-0 fs-11.5 font-semibold uppercase tracking-wider',
            {
              'text-[var(--sy-amber)]': app.decisions.count() > 0,
              'text-[var(--sy-text-secondary)]': app.decisions.count() === 0,
            },
          ]}
          data-testid="rail-heading"
        >
          Decisions
          <Show when={!app.ui.firstRun()}> · {app.decisions.count()}</Show>
        </h2>
        <Show when={app.decisions.count() > 0}>
          <button
            type="button"
            class="sy-btn sy-btn-sm text-[var(--sy-blue)]"
            data-testid="rail-open-all"
            onClick={() => app.decisions.open()}
          >
            Go through all
          </button>
        </Show>
      </div>

      <div
        ref={(el) => {
          railEl = el;
        }}
        class="relative flex-1 min-h-0 overflow-y-auto px-3 pt-1.5 pb-4"
        role="region"
        aria-labelledby="sy-decisions-heading"
        data-testid="decisions-rail"
      >
        <Show
          when={!app.ui.firstRun()}
          fallback={
            <p class="px-1 fs-13 leading-relaxed text-[var(--sy-text-secondary)]">
              When an agent is blocked on a decision, its question lands here with its options and
              an “Ask about this” button, so you can find out what you&apos;re agreeing to before
              you answer.
            </p>
          }
        >
          <Show when={app.decisions.empty()}>
            <p class="px-1 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]" data-testid="rail-empty">
              No pending decisions. Questions, requests and override requests from agents, vetoes
              and finished work to review land here.
            </p>
          </Show>

          <Collapse
            when={
              app.decisions.autoDecidingEntries().length > 0 && {
                label: app.decisions.autoSegmentLabel(),
                count: app.decisions.autoDecidingCount(),
                entries: app.decisions.autoDecidingEntries(),
              }
            }
          >
            {(seg) => (
              <section class="mb-3" data-testid="decisions-segment-auto">
                <h3 class="m-0 pt-1 pb-1.5 px-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-amber)]">
                  {seg().label} · {seg().count}
                </h3>
                <ul class="m-0 p-0 list-none">
                  <PresenceList
                    gap={1.5}
                    each={seg().entries}
                    keyOf={(it) => it.key}
                    flipId={(it) => `d:${it.key}`}
                  >
                    {(item) => (
                      <Show
                        when={item().kind === 'group' ? item() : undefined}
                        fallback={
                          <DecisionItem
                            entry={item().kind === 'single' ? (item() as { kind: 'single'; entry: typeof app.decisions.entries extends () => (infer E)[] ? E : never }).entry : (item() as { kind: 'group'; entries: (typeof app.decisions.entries extends () => (infer E)[] ? E : never)[] }).entries[0]}
                          />
                        }
                      >
                        {(grp) => <DecisionGroup group={grp() as Extract<ReturnType<typeof item>, { kind: 'group' }>} />}
                      </Show>
                    )}
                  </PresenceList>
                </ul>
              </section>
            )}
          </Collapse>

          <Collapse
            when={
              app.decisions.waitingEntries().length > 0 && {
                count: app.decisions.waitingCount(),
                entries: app.decisions.waitingEntries(),
              }
            }
          >
            {(seg) => (
              <section class="mb-2" data-testid="decisions-segment-waiting">
                <h3 class="m-0 pt-1 pb-1.5 px-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                  Waiting on you · {seg().count}
                </h3>
                <ul class="m-0 p-0 list-none">
                  <PresenceList
                    gap={1.5}
                    each={seg().entries}
                    keyOf={(it) => it.key}
                    flipId={(it) => `d:${it.key}`}
                  >
                    {(item) => (
                      <Show
                        when={item().kind === 'group' ? item() : undefined}
                        fallback={
                          <DecisionItem
                            entry={item().kind === 'single' ? (item() as { kind: 'single'; entry: typeof app.decisions.entries extends () => (infer E)[] ? E : never }).entry : (item() as { kind: 'group'; entries: (typeof app.decisions.entries extends () => (infer E)[] ? E : never)[] }).entries[0]}
                          />
                        }
                      >
                        {(grp) => <DecisionGroup group={grp() as Extract<ReturnType<typeof item>, { kind: 'group' }>} />}
                      </Show>
                    )}
                  </PresenceList>
                </ul>
              </section>
            )}
          </Collapse>

          <Collapse when={app.decisions.recentDecided().length > 0 && app.decisions.recentDecided()}>
            {(decided) => (
              <section class="pt-2" data-testid="decisions-segment-decided">
                <h3 class="m-0 pt-2 pb-1.5 px-1 fs-10.5 font-semibold uppercase tracking-wider text-[var(--sy-green)]">
                  Decided · {decided().length}
                </h3>
                <ul class="m-0 p-0 list-none">
                  <PresenceList
                    gap={1.5}
                    each={decided()}
                    keyOf={(e) => e.key}
                    flipId={(e) => `d:${e.key}`}
                  >
                    {(entry) => <DecisionItem entry={entry()} />}
                  </PresenceList>
                </ul>
              </section>
            )}
          </Collapse>

          <Collapse when={app.decisions.holds().length > 0 && app.decisions.holds()}>
            {(holds) => (
              <>
                <h3 class="m-0 pt-4 pb-1.5 px-1 fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
                  Your holds · {holds().length}
                </h3>
                <ul class="m-0 p-0 list-none">
                  <PresenceList
                    gap={1.5}
                    each={holds()}
                    keyOf={(h) => h.id}
                    flipId={(h) => `hold:${h.sid}`}
                  >
                    {(h) => (
                      <div
                        data-hold={h().sid}
                        class="flex items-start gap-2 rounded-[var(--sy-radius-md)] px-2.5 py-2 fs-12 bg-[var(--sy-raised)]"
                      >
                        <Icon name="lock" size={12} />
                        <span class="flex-1 min-w-0 break-words text-[var(--sy-text-secondary)]">
                          {h().summary}
                        </span>
                        <Tooltip text="Allow automatic actions here again">
                          <button
                            type="button"
                            class="sy-btn sy-btn-sm shrink-0"
                            data-testid={`hold-release-${h().sid}`}
                            disabled={app.control.busy.has(h().id)}
                            onClick={() => void app.control.releaseHold(h())}
                          >
                            Release
                          </button>
                        </Tooltip>
                      </div>
                    )}
                  </PresenceList>
                </ul>
              </>
            )}
          </Collapse>

          <div class="pt-4 px-1">
            <ActionsTimeline limit={6} />
            <div class="flex flex-wrap items-center gap-2 mt-1">
              <button
                type="button"
                class="sy-btn sy-btn-sm text-[var(--sy-blue)]"
                data-testid="open-decisions"
                onClick={() => app.ui.decisionsOpen.set(true)}
              >
                Decisions log
              </button>
              <button
                type="button"
                class="sy-btn sy-btn-sm text-[var(--sy-blue)]"
                data-testid="open-audit"
                onClick={() => app.ui.auditOpen.set(true)}
              >
                Full audit log
              </button>
            </div>
          </div>
        </Show>
      </div>
    </div>
  );
}

export default DecisionsRail;
