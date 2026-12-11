import { useInRouter, useNavigate } from '@solidjs/router';
import { For, Match, Show, Switch, createEffect, createMemo, createSignal, untrack } from 'solid-js';
import type { JSX } from '@solidjs/web';
import type { DecisionEntry } from '../../core/state/decisions.store';
import { fromTextField } from '../../core/state/questions-logic';
import type { WorkItem } from '../../core/state/work-logic';
import { useApp } from '../../core/app-context';
import { PrepareDecisionCard } from '../checkout/PrepareDecisionCard';
import { DeployApprovalCard } from '../deploy/DeployApprovalCard';
import { QuestionCard } from '../questions/QuestionCard';
import { SideConversation } from '../questions/SideConversation';
import { RunbookApprovalCard } from '../runbook/RunbookApprovalCard';
import { Contained } from '../../shared/Contained';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { ENTER_POP, EASE_OUT, animationsEnabled, motionMs } from '../../shared/motion/motion';
import { Tooltip } from '../../shared/Tooltip';
import { ReviewPanel } from '../../views/plan/ReviewPanel';
import { BatchConfirm } from './BatchConfirm';
import { OverrideCard, PolicyCard, RequestCard, ShellsCard, VetoCard } from './DecisionCards';
import { DecisionQueue } from './DecisionQueue';
import './DecisionsDialog.css';

/** A decision arriving in the detail pane: the app's card entrance, a little subtler. */
const DETAIL_IN: Keyframe[] = [{ opacity: 0, transform: 'translateY(6px)' }, ENTER_POP[1]];

/** Keys that belong to a menu, a list or a nested dialog opened over this one. */
function inOverlay(target: EventTarget | null): boolean {
  return !!(target as HTMLElement | null)?.closest?.('[role="menu"], [role="listbox"], [role="alertdialog"]');
}

/**
 * The one Decisions dialog every page opens, at a fixed size whatever it shows. Left: the
 * queue, grouped by project and oldest first. Right: one decision, always with the same
 * anatomy (kind and who asks, the ask, the recommendation, one primary action with the
 * rest beside it, a typed answer, the quiet links). Answering one moves on to the next;
 * after the last it says so and stays. J/K or the arrows move through the queue; the
 * card's own keys (Enter, N, D, 1–9) are in QuestionCard. Esc closes the side chat, then
 * the batch confirmation, then the dialog, and focus goes back to where it came from. On a
 * phone one decision is the whole screen and the queue is the inbox behind it.
 */
export function DecisionsDialog() {
  const app = useApp();
  const navigate = useInRouter() ? useNavigate() : null;
  const [decided, setDecided] = createSignal<Record<string, 'approve' | 'deny'>>({});
  let detailEl: HTMLElement | undefined;

  const current = () => (app.decisions.batchOpen() ? null : app.decisions.current());
  const currentList = createMemo<DecisionEntry[]>(() => {
    const c = current();
    return c ? [c] : [];
  });
  const need = () => app.decisions.count();
  const thread = () => (app.questions.threadOpen() ? current()?.question : undefined);

  /** Esc: the side chat first, then the batch confirmation, then the dialog. */
  const onEscape = () => {
    if (app.questions.threadOpen()) app.questions.threadOpen.set(false);
    else if (app.decisions.batchOpen()) app.decisions.closeBatch();
    else app.decisions.close();
  };

  const handleKey = (ev: KeyboardEvent) => {
    if (ev.key === 'Escape') {
      if (fromTextField(ev.target) && (ev.target as HTMLInputElement).value) return;
      if (inOverlay(ev.target)) return;
      ev.preventDefault();
      onEscape();
      return;
    }
    if (ev.defaultPrevented || ev.metaKey || ev.ctrlKey || ev.altKey) return;
    if (fromTextField(ev.target) || inOverlay(ev.target) || app.decisions.batchOpen()) return;
    const delta =
      ev.key === 'j' || ev.key === 'J' || ev.key === 'ArrowDown' || ev.key === 'ArrowRight'
        ? 1
        : ev.key === 'k' || ev.key === 'K' || ev.key === 'ArrowUp' || ev.key === 'ArrowLeft'
          ? -1
          : 0;
    if (!delta) return;
    ev.preventDefault();
    app.decisions.move(delta);
  };

  // Answering, snoozing or handing a question to the orchestrator moves on.
  createEffect(
    () => app.questions.acted(),
    (a) => {
      if (!a) return;
      // Where the dialog is at the moment of the answer; the batch moves on by itself.
      const here = untrack(() => !app.decisions.batchOpen() && app.decisions.currentKey() === `q:${a.id}`);
      if (here) app.decisions.advance(`q:${a.id}`);
    },
  );

  // Keys, and the clock behind "waiting 4m", while the dialog is open.
  createEffect(
    () => app.decisions.isOpen(),
    (open) => {
      if (!open || typeof document === 'undefined') return;
      document.addEventListener('keydown', handleKey);
      const timer = setInterval(() => app.decisions.now.set(Date.now()), 15_000);
      return () => {
        document.removeEventListener('keydown', handleKey);
        clearInterval(timer);
      };
    },
  );

  // The decision changed: it arrives with the app's card entrance, and the keyboard stays
  // in the pane when the button that had focus went away with the last one.
  createEffect(
    () => (app.decisions.batchOpen() ? 'batch' : app.decisions.currentKey()),
    (key, prev) => {
      const el = detailEl;
      if (!el || prev === undefined || key === prev) return;
      if (animationsEnabled()) {
        (el.firstElementChild as HTMLElement | null)?.animate(DETAIL_IN, {
          duration: motionMs('base'),
          easing: EASE_OUT,
        });
      }
      queueMicrotask(() => {
        const active = document.activeElement;
        if (!active || active === document.body || !active.isConnected) el.focus({ preventScroll: true });
      });
    },
  );

  const done = (e: DecisionEntry, delay?: number) => app.decisions.advance(e.key, delay);

  const decidedHere = (e: DecisionEntry, decision: 'approve' | 'deny') => {
    setDecided((d) => ({ ...d, [e.key]: decision }));
    done(e);
  };

  const reviewItem = (e: DecisionEntry): WorkItem | null =>
    (e.sessionId && app.work.byId()[e.sessionId]) || e.review || null;

  const openSession = (e: DecisionEntry) => {
    const it = e.sessionId ? app.work.byId()[e.sessionId] : undefined;
    if (!it) return;
    app.decisions.close();
    if (navigate) navigate(`/work/${encodeURIComponent(it.sid)}`);
    else app.ui.openInWork(it);
  };

  const openLog = () => {
    app.decisions.close();
    app.ui.decisionsOpen.set(true);
  };

  const positionText = () => `${app.decisions.position().index + 1} of ${app.decisions.position().total}`;
  const Position = () => (
    <span class="sy-decisions-pos max-md:hidden" data-testid="decisions-position">
      {positionText()}
    </span>
  );

  /** A card with its own body (deploy, runbook, checkout prep, review): the same first row. */
  const Framed = (props: { entry: DecisionEntry; chip: string; testId?: string; children: JSX.Element }) => (
    <div class="sy-decisions-framed" data-testid={props.testId}>
      <header class="sy-q-meta">
        <span class="sy-q-chip" data-kind="attention">
          {props.chip}
        </span>
        <span class="sy-q-meta-text">{props.entry.meta}</span>
        <Position />
      </header>
      {props.children}
    </div>
  );

  return (
    <ModalDialog
      open={app.decisions.isOpen()}
      onOpenChange={(next) => {
        if (!next) onEscape();
      }}
      labelledBy="sy-decisions-dialog-heading"
      panelClass="sy-decisions"
    >
      <div
        class="sy-decisions-shell"
        data-testid="questions-panel"
        data-thread={thread() ? '' : undefined}
        data-batch={app.decisions.batchOpen() ? '' : undefined}
      >
        <header class="sy-decisions-head" data-dialog-header="">
          <h2 id="sy-decisions-dialog-heading" class="m-0 fs-15 font-semibold text-[var(--sy-text)]">
            Decisions
          </h2>
          <span class="fs-12.5 text-[var(--sy-text-secondary)] max-md:hidden" data-testid="decisions-need">
            {need() === 0 ? 'Nothing needs you' : need() === 1 ? '1 needs you' : `${need()} need you`}
          </span>
          <span class="flex-1" />
          <Show when={current() && app.decisions.position().index >= 0}>
            <div class="flex items-center md:hidden" role="group" aria-label="Move through the queue">
              <button
                type="button"
                class="sy-icon-btn"
                aria-label="Previous decision"
                data-testid="decisions-prev"
                disabled={app.decisions.position().index <= 0}
                onClick={() => app.decisions.move(-1)}
              >
                <span class="inline-flex rotate-180">
                  <Icon name="chevron-right" size={16} />
                </span>
              </button>
              <span class="sy-decisions-pos px-1" aria-live="polite" data-testid="decisions-position-phone">
                {positionText()}
              </span>
              <button
                type="button"
                class="sy-icon-btn"
                aria-label="Next decision"
                data-testid="decisions-next"
                disabled={app.decisions.position().index >= app.decisions.position().total - 1}
                onClick={() => app.decisions.move(1)}
              >
                <Icon name="chevron-right" size={16} />
              </button>
            </div>
          </Show>
          <span class="fs-12 text-[var(--sy-text-muted)] max-md:hidden">Oldest first</span>
          <span class="max-md:hidden">
            <Tooltip text="What was decided, by whom and when">
              <button type="button" class="sy-q-quiet" data-testid="decisions-open-log" onClick={openLog}>
                Log
              </button>
            </Tooltip>
          </span>
          {/* One control: × at the right on a desktop, back at the left on a phone. */}
          <button
            type="button"
            class="sy-icon-btn sy-decisions-close"
            aria-label="Close"
            data-testid="questions-close"
            onClick={() => app.decisions.close()}
          >
            <span class="max-md:hidden inline-flex">
              <Icon name="close" size={15} />
            </span>
            <span class="md:hidden inline-flex rotate-180">
              <Icon name="chevron-right" size={18} />
            </span>
          </button>
        </header>

        <Show when={app.questions.error() || app.control.error()}>
          {(err) => (
            <div role="alert" class="sy-decisions-error" data-testid="questions-error">
              {err()}
            </div>
          )}
        </Show>

        <div class="sy-decisions-body">
          <DecisionQueue />

          <main
            ref={(el) => {
              detailEl = el;
            }}
            class="sy-decisions-detail"
            tabindex="-1"
            data-dialog-focus=""
            aria-label="The decision"
            data-testid="questions-detail"
          >
            <Show
              when={!app.decisions.batchOpen()}
              fallback={
                <div class="sy-decisions-slot">
                  <BatchConfirm />
                </div>
              }
            >
              <For
                each={currentList()}
                keyed={(item) => item.key}
                fallback={
                  <div class="sy-decisions-empty" role="status" data-testid="decisions-empty">
                    <span class="text-[var(--sy-green)]">
                      <Icon name="check-circle" size={28} />
                    </span>
                    <p class="m-0 fs-17 font-semibold text-[var(--sy-text)]">All caught up</p>
                    <p class="m-0 fs-13 text-[var(--sy-text-secondary)]">
                      Nothing needs you right now. When an agent needs a decision, it shows up here.
                    </p>
                  </div>
                }
              >
                {(e) => (
                  <div class="sy-decisions-slot" data-entry={e().key}>
                    <Switch>
                      <Match when={e().kind === 'question' ? e().question : undefined}>
                        {(q) => (
                          <>
                            <QuestionCard question={q()} layout="detail" shortcuts trailing={<Position />} />
                            <Show when={!app.questions.threadOpen() && q().messages.length > 0}>
                              <div class="sy-decisions-strip">
                                <button
                                  type="button"
                                  class="sy-q-quiet"
                                  data-testid="thread-reopen"
                                  onClick={() => app.questions.threadOpen.set(true)}
                                >
                                  <Icon name="git-branch" size={13} />
                                  Show the side chat ({q().messages.length})
                                </button>
                              </div>
                            </Show>
                          </>
                        )}
                      </Match>
                      <Match when={e().kind === 'request'}>
                        <RequestCard entry={e()} trailing={<Position />} onDone={(d) => done(e(), d)} />
                      </Match>
                      <Match when={e().kind === 'policy'}>
                        <PolicyCard entry={e()} trailing={<Position />} onDone={(d) => done(e(), d)} />
                      </Match>
                      <Match when={e().kind === 'override'}>
                        <OverrideCard entry={e()} trailing={<Position />} onDone={(d) => done(e(), d)} />
                      </Match>
                      <Match when={e().kind === 'veto'}>
                        <VetoCard
                          entry={e()}
                          trailing={<Position />}
                          onDone={(d) => done(e(), d)}
                          onOpenSession={() => openSession(e())}
                        />
                      </Match>
                      <Match when={e().kind === 'shells'}>
                        <ShellsCard entry={e()} trailing={<Position />} onDone={(d) => done(e(), d)} />
                      </Match>
                      <Match when={e().kind === 'deploy' ? e().deploy : undefined}>
                        {(d) => (
                          <Framed entry={e()} chip="Deploy">
                            <DeployApprovalCard
                              deploy={d()}
                              pending={e().pending}
                              decided={decided()[e().key]}
                              onDecision={(decision) => decidedHere(e(), decision)}
                            />
                          </Framed>
                        )}
                      </Match>
                      <Match when={e().kind === 'runbook' ? e().runbook : undefined}>
                        {(a) => (
                          <Framed entry={e()} chip="Runbook">
                            <Contained name="This runbook card">
                              <RunbookApprovalCard
                                application={a()}
                                pending={e().pending}
                                decided={decided()[e().key]}
                                onDecision={(decision) => decidedHere(e(), decision)}
                              />
                            </Contained>
                          </Framed>
                        )}
                      </Match>
                      <Match when={e().kind === 'prepare' ? e().prepare : undefined}>
                        {(f) => (
                          <Framed entry={e()} chip="Checkout prep">
                            <Contained name="This card">
                              <PrepareDecisionCard failure={f()} pending={e().pending} onDone={() => done(e())} />
                            </Contained>
                          </Framed>
                        )}
                      </Match>
                      <Match when={e().kind === 'review'}>
                        <Framed entry={e()} chip="Review" testId="decision-review">
                          <div class="flex-1 min-h-[320px] flex flex-col rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)]">
                            <ReviewPanel
                              class="flex-1"
                              item={reviewItem(e())}
                              embedded={true}
                              onDecided={() => done(e())}
                            />
                          </div>
                        </Framed>
                      </Match>
                    </Switch>
                  </div>
                )}
              </For>
            </Show>
          </main>

          <Show when={thread()}>
            {(q) => (
              <div class="sy-decisions-thread">
                <div class="sy-backdrop flex-1 md:hidden" onClick={() => app.questions.threadOpen.set(false)} />
                <aside
                  class="sy-decisions-thread-panel sy-drawer-bottom md:animate-none"
                  aria-label="Side chat"
                  data-testid="side-conversation"
                >
                  <SideConversation question={q()} onClose={() => app.questions.threadOpen.set(false)} />
                </aside>
              </div>
            )}
          </Show>
        </div>
      </div>
    </ModalDialog>
  );
}

export default DecisionsDialog;
