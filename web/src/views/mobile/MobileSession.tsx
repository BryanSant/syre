import { useInRouter, useParams } from '@solidjs/router';
import { For, Match, Show, Switch, createMemo, createSignal } from 'solid-js';
import { VETO_REASONS, type VetoReason, causeLine } from '../../core/models/control.models';
import { deliveryOutcomeLine } from '../../core/models/review.models';
import { routeSid } from '../../core/routing/sid-links';
import { formatSince } from '../../core/state/questions-logic';
import { useApp } from '../../core/app-context';
import { AdoptButton } from '../../features/control/AdoptButton';
import { shortWhen } from '../../features/control/PauseEverything';
import { sessionActions } from '../../features/control/SessionControls';
import { DecisionItem } from '../../features/decisions/DecisionItem';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { onRadioGroupKey, radioTabIndex } from '../../shared/SegmentedRadio';
import { SessionTokenMeter } from '../../shared/SessionTokenMeter';
import { tokensFromChat } from '../../shared/token-format';
import { ControlLabel } from '../ControlLabel';

/**
 * A session on a phone: what it is doing and why, its question with the options to tap,
 * the controls (suspend, hold, veto) with big targets, and the receipts of what you did.
 */
export function MobileSession() {
  const app = useApp();
  const params = useInRouter() ? useParams<{ sid?: string }>() : ({} as { sid?: string });

  const sid = createMemo(() => routeSid(params.sid ?? ''));
  const item = createMemo(() => app.work.bySid(sid()) ?? null);

  const tokenTotals = createMemo(() => {
    const it = item();
    if (!it) return null;
    if (it.observed) return app.observed.views()[it.id]?.tokens ?? null;
    return tokensFromChat(it.chat);
  });

  const entry = createMemo(() => {
    const it = item();
    return it ? app.decisions.entryFor(it.id) : undefined;
  });

  const actions = createMemo(() => {
    const it = item();
    return it
      ? sessionActions(it.kind, it.status)
      : { suspend: false, resume: false, cancel: false, veto: false };
  });

  const busy = createMemo(() => {
    const it = item();
    return !!it && app.control.isBusy(it.id);
  });

  const cause = createMemo(() => {
    const it = item();
    const c = it?.task?.cause ?? it?.chat?.cause;
    return it && c && c.actor === 'user' ? causeLine(it.status, c) : '';
  });

  const receipts = createMemo(() => {
    const it = item();
    if (!it) return [];
    return app.control
      .events()
      .filter((e) => (it.kind === 'task' ? e.task_id === it.id : e.chat_id === it.id))
      .slice(0, 8);
  });

  const [vetoing, setVetoing] = createSignal(false);
  const [reason, setReason] = createSignal<VetoReason | ''>('');
  const [draft, setDraft] = createSignal('');
  const [approving, setApproving] = createSignal(false);
  const [reviewNote, setReviewNote] = createSignal('');

  const suspend = () => {
    const it = item();
    if (!it) return;
    void (it.kind === 'task' ? app.control.suspendTask(it.id) : app.control.suspendChat(it.id));
  };

  const resume = () => {
    const it = item();
    if (!it) return;
    void (it.kind === 'task' ? app.control.resumeTask(it.id) : app.control.resumeChat(it.id));
  };

  const veto = async () => {
    const it = item();
    const r = reason();
    if (!it || !r) return;
    const ok =
      it.kind === 'task'
        ? await app.control.vetoTask(it.id, r)
        : await app.control.vetoChat(it.id, r);
    if (ok) {
      setVetoing(false);
      setReason('');
    }
  };

  /** Approves the work on the hub (which also approves its PR with gh). */
  const approve = async () => {
    const it = item();
    if (!it) return;
    setApproving(true);
    try {
      const res = await app.work.review(it.id, 'approved');
      setReviewNote(['Approved.', deliveryOutcomeLine(res.review)].filter(Boolean).join(' '));
    } catch (err) {
      setReviewNote(err instanceof Error ? err.message : 'Could not approve');
    } finally {
      setApproving(false);
    }
  };

  const reply = () => {
    const it = item();
    const t = draft().trim();
    if (!it?.chat || !t) return;
    if (app.agentChat.send(it.chat, t)) setDraft('');
  };

  return (
    <div class="flex flex-col h-full min-h-0 overflow-y-auto bg-[var(--sy-bg-canvas)] text-[var(--sy-text)]">
      <div class="px-4 pt-4 pb-1">
        <a
          href="/inbox"
          class="sy-btn sy-btn-sm h-[44px] -ml-2 no-underline"
          data-testid="mobile-back"
        >
          <span class="inline-flex rotate-180">
            <Icon name="chevron-right" size={12} />
          </span>
          Inbox
        </a>
      </div>

      <Show
        when={item()}
        fallback={
          <Show
            when={!app.ui.workLoaded()}
            fallback={
              <p
                class="px-4 pt-4 fs-13 text-[var(--sy-text-secondary)]"
                role="status"
                data-testid="mobile-session-not-found"
              >
                No session {displayId(sid())} here (it may have been removed).
              </p>
            }
          >
            <p
              class="px-4 pt-4 fs-13 text-[var(--sy-text-secondary)]"
              role="status"
              data-testid="mobile-session-loading"
            >
              Loading session {displayId(sid())}…
            </p>
          </Show>
        }
      >
        {(it) => (
          <>
            <div class="px-4 flex items-center gap-2">
              <ControlLabel label={it().control} />
              <h1 class="m-0 fs-15 font-semibold truncate">
                {it().sessionKind === 'terminal' ? 'terminal' : it().agent} · {it().title}
              </h1>
            </div>
            <div class="px-4 pt-1 flex flex-wrap items-center gap-x-1.5 fs-12.5 text-[var(--sy-text-secondary)]">
              <span>
                {displayId(it().sid)} · {it().machine} · started {formatSince(it().createdAt)} ago
                {it().origin === 'orchestrator' ? ' by the orchestrator' : ''}
              </span>
              <Show when={tokenTotals()}>
                {(tok) => (
                  <>
                    <span aria-hidden="true">·</span>
                    <SessionTokenMeter totals={tok()} />
                  </>
                )}
              </Show>
            </div>

            <Show when={entry()}>
              {(e) => (
                <div class="mx-4 mt-4" data-testid="mobile-session-decision">
                  <DecisionItem entry={e()} />
                </div>
              )}
            </Show>

            <dl class="mx-4 mt-4 grid grid-cols-[52px_minmax(0,1fr)] gap-x-2.5 gap-y-1.5 fs-13 leading-snug">
              <dt class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">GOAL</dt>
              <dd class="m-0">{it().goal}</dd>
              <dt class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">NOW</dt>
              <dd class="m-0" aria-live="polite">
                {it().now}
              </dd>
              <Show when={cause()}>
                {(why) => (
                  <>
                    <dt class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">WHY</dt>
                    <dd class="m-0">{why()}</dd>
                  </>
                )}
              </Show>
            </dl>

            <div class="grid grid-cols-2 gap-2 px-4 pt-4" role="group" aria-label="Controls">
              <Show when={!it().observed}>
                <Show
                  when={actions().resume}
                  fallback={
                    <button
                      type="button"
                      class="sy-btn sy-btn-soft h-[44px]"
                      data-testid="mobile-suspend"
                      disabled={busy() || !actions().suspend}
                      onClick={suspend}
                    >
                      Suspend
                    </button>
                  }
                >
                  <button
                    type="button"
                    class="sy-btn sy-btn-soft h-[44px] text-[var(--sy-violet)]"
                    data-testid="mobile-resume-session"
                    disabled={busy()}
                    onClick={resume}
                  >
                    Resume
                  </button>
                </Show>

                <Show
                  when={it().hold}
                  fallback={
                    <button
                      type="button"
                      class="sy-btn sy-btn-soft h-[44px]"
                      data-testid="mobile-hold"
                      disabled={busy() || !it().live}
                      onClick={() => void app.control.holdSession(it().kind, it().id)}
                    >
                      Hold
                    </button>
                  }
                >
                  {(h) => (
                    <button
                      type="button"
                      class="sy-btn sy-btn-soft h-[44px] text-[var(--sy-amber)]"
                      data-testid="mobile-release"
                      disabled={app.control.isBusy(h().id)}
                      onClick={() => void app.control.releaseHold(h())}
                    >
                      Release hold
                    </button>
                  )}
                </Show>

                <button
                  type="button"
                  class="sy-btn h-[44px] bg-[var(--sy-red-soft)] text-[#f3a3a3]"
                  data-testid="mobile-veto"
                  disabled={busy() || !(actions().veto || it().column === 'review')}
                  onClick={() => setVetoing(true)}
                >
                  Veto…
                </button>
              </Show>

              <Switch
                fallback={
                  <a
                    class={[
                      'sy-btn sy-btn-soft h-[44px] no-underline',
                      { 'col-span-2': it().observed },
                    ]}
                    href={`/work/${encodeURIComponent(it().sid)}`}
                  >
                    Open full view
                  </a>
                }
              >
                <Match when={!it().observed && it().column === 'review'}>
                  <button
                    type="button"
                    class="sy-btn sy-btn-soft h-[44px]"
                    data-testid="mobile-approve"
                    disabled={approving()}
                    onClick={() => void approve()}
                  >
                    Approve
                  </button>
                </Match>
                <Match when={it().observed && it().sessionKind !== 'terminal'}>
                  <AdoptButton
                    class="justify-center"
                    taskId={it().id}
                    agent={it().agent}
                    status={it().status}
                  />
                  <a
                    class="sy-btn sy-btn-soft h-[44px] no-underline"
                    href={`/work/${encodeURIComponent(it().sid)}`}
                  >
                    Open full view
                  </a>
                </Match>
              </Switch>
            </div>

            <Show when={!it().observed && (it().kind === 'chat' || it().column === 'review')}>
              <div class="grid grid-cols-1 gap-2 px-4 pt-2">
                <button
                  type="button"
                  class="sy-btn sy-btn-soft h-[44px]"
                  data-testid="mobile-review-changes"
                  onClick={() => {
                    const x = it();
                    const task = x.kind === 'task' ? x.id : x.chat?.task_id;
                    if (task) app.changes.open({ kind: 'review', taskId: task, title: x.title });
                    else app.changes.open({ kind: 'chat', chatId: x.chat?.id ?? x.id, range: { scope: 'merge_base' }, title: x.title });
                  }}
                >
                  <Icon name="file-edit" size={13} />
                  {(it().kind === 'task' ? it().id : it().chat?.task_id) ? 'Review changes' : 'Changes'}
                </button>
              </div>
            </Show>

            <Show when={reviewNote()}>
              {(note) => (
                <p
                  class="mx-4 mt-2 mb-0 fs-12.5 text-[var(--sy-text-secondary)]"
                  role="status"
                  data-testid="mobile-review-note"
                >
                  {note()}
                </p>
              )}
            </Show>

            <Show when={it().kind === 'chat' && it().chat}>
              <form
                class="mx-4 mt-4 flex gap-2"
                onSubmit={(ev) => {
                  ev.preventDefault();
                  reply();
                }}
              >
                <label class="sy-sr-only" for="sy-mobile-reply">
                  Reply to {it().agent}
                </label>
                <input
                  id="sy-mobile-reply"
                  class="sy-field flex-1 h-[44px]"
                  placeholder="Reply…"
                  data-testid="mobile-reply"
                  value={draft()}
                  onInput={(ev) => setDraft(ev.currentTarget.value)}
                />
                <button
                  type="submit"
                  class="sy-btn sy-btn-primary h-[44px]"
                  disabled={!draft().trim()}
                >
                  Send
                </button>
              </form>
            </Show>

            <h2 class="px-4 pt-5 mb-1 fs-12 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
              Receipts
            </h2>
            <ul class="m-0 px-4 pb-6 list-none space-y-1.5" data-testid="mobile-receipts">
              <For
                each={receipts()}
                fallback={
                  <li class="fs-13 text-[var(--sy-text-muted)]">Nothing you did here yet.</li>
                }
              >
                {(e) => (
                  <li class="flex gap-2.5 fs-13">
                    <span class="text-[var(--sy-green)]" aria-hidden="true">
                      ✓
                    </span>
                    <time
                      class="font-mono-ide fs-11.5 text-[var(--sy-text-muted)] shrink-0"
                      datetime={e.created_at}
                    >
                      {shortWhen(e.created_at)}
                    </time>
                    <span class="break-words">{e.summary}</span>
                  </li>
                )}
              </For>
            </ul>

            <ModalDialog
              open={vetoing()}
              onOpenChange={(next) => setVetoing(next)}
              align="sheet"
              labelledBy="sy-mveto-title"
              panelClass="w-full p-5 pb-7"
            >
              <h2 id="sy-mveto-title" class="m-0 mt-3 fs-16 font-semibold">
                Veto: why?
              </h2>
              <p class="mt-1 mb-3 fs-13 text-[var(--sy-text-secondary)]">
                It stops, and the orchestrator remembers not to retry it the same way.
              </p>
              <div
                class="grid grid-cols-2 gap-2"
                role="radiogroup"
                aria-label="Veto reason"
                onKeyDown={(ev) =>
                  onRadioGroupKey(
                    ev,
                    VETO_REASONS.map((r) => r.id),
                    reason(),
                    setReason,
                  )
                }
              >
                <For each={VETO_REASONS}>
                  {(r, i) => (
                    <button
                      type="button"
                      role="radio"
                      tabindex={radioTabIndex(reason() === r.id, i(), reason() !== '')}
                      class={[
                        'sy-btn sy-btn-soft h-[44px]',
                        { '!bg-[var(--sy-red-soft)]': reason() === r.id },
                      ]}
                      aria-checked={reason() === r.id ? 'true' : 'false'}
                      onClick={() => setReason(r.id)}
                    >
                      {r.label}
                    </button>
                  )}
                </For>
              </div>
              <div class="grid gap-2 mt-4">
                <button
                  type="button"
                  class="sy-btn h-[44px] bg-[var(--sy-red)] !text-[#1e0b0b] font-semibold"
                  data-testid="mobile-veto-confirm"
                  disabled={!reason()}
                  onClick={() => void veto()}
                >
                  Veto
                </button>
                <button
                  type="button"
                  class="sy-btn sy-btn-soft h-[44px]"
                  data-dialog-focus=""
                  onClick={() => setVetoing(false)}
                >
                  Cancel
                </button>
              </div>
            </ModalDialog>
          </>
        )}
      </Show>
    </div>
  );
}

export default MobileSession;
