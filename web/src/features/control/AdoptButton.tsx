import { useInRouter, useNavigate } from '@solidjs/router';
import { Match, Show, Switch, createMemo, createSignal } from 'solid-js';
import type { AdoptObservedResult } from '../../core/models/control.models';
import { isAdoptEligibleAgent } from '../../core/state/session-handoff.store';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { KPopover } from '../../shared/Popover';
import { Tooltip } from '../../shared/Tooltip';

function isConflictBusy(c: AdoptObservedResult): boolean {
  return c.status === 'working' || c.status === 'awaiting_decision' || (c.active_jobs ?? 0) > 0;
}

export interface AdoptButtonProps {
  taskId: string;
  agent?: string;
  status?: string;
  compact?: boolean;
  class?: string;
}

/**
 * Adopt button for observed (external) CLI sessions (SYR-JN03G):
 *  - Exited (no live PID/lock): auto-adopts immediately without a popover.
 *  - Live idle PID: inline popover asking to close the CLI process and resume in Syre.
 *  - Live working/awaiting_decision PID: inline popover offering "Adopt when idle" (default)
 *    and "Interrupt & adopt" (red danger button with tooltip warning).
 *  - Live lock without stoppable PID / IDE host: inline hint to close it in its app first.
 *  - Armed "Adopt when idle": shows cancellable "Waiting to adopt… ×".
 */
export function AdoptButton(props: AdoptButtonProps) {
  const app = useApp();
  const navigate = useInRouter() ? useNavigate() : null;

  const eligible = createMemo(
    () => isAdoptEligibleAgent(props.agent ?? '') && (props.status ?? '') !== 'canceled',
  );
  const waiting = createMemo(() => app.handoff.isWaitingAdopt(props.taskId));
  const [busy, setBusy] = createSignal(false);
  const [popoverOpen, setPopoverOpen] = createSignal(false);
  const [conflict, setConflict] = createSignal<AdoptObservedResult | null>(null);
  const [error, setError] = createSignal('');

  const closePopover = () => {
    setPopoverOpen(false);
    setConflict(null);
    setError('');
  };

  const openAdopted = (res: AdoptObservedResult) => {
    const target = res.chat_sid || res.chat_id;
    if (!target) return;
    if (navigate) {
      navigate(`/work/${encodeURIComponent(target)}`);
    } else {
      app.ui.openInWork(target);
    }
  };

  const onAdoptClick = async (ev: MouseEvent) => {
    ev.stopPropagation();
    if (busy()) return;
    setBusy(true);
    setError('');
    setConflict(null);
    try {
      const res = await app.handoff.adopt(props.taskId, 'auto');
      if (res.state === 'adopted') {
        setPopoverOpen(false);
        openAdopted(res);
      } else {
        setConflict(res);
        setPopoverOpen(true);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not adopt session');
      setPopoverOpen(true);
    } finally {
      setBusy(false);
    }
  };

  const confirmWhenIdle = async () => {
    if (busy()) return;
    setBusy(true);
    setError('');
    try {
      const res = await app.handoff.adopt(props.taskId, 'when_idle');
      if (res.state === 'adopted') {
        closePopover();
        openAdopted(res);
      } else if (res.state === 'waiting') {
        closePopover();
      } else {
        setConflict(res);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not schedule adopt');
    } finally {
      setBusy(false);
    }
  };

  const confirmInterrupt = async () => {
    if (busy()) return;
    setBusy(true);
    setError('');
    try {
      const res = await app.handoff.adopt(props.taskId, 'interrupt');
      if (res.state === 'adopted') {
        closePopover();
        openAdopted(res);
      } else {
        setConflict(res);
        if (res.reason) setError(res.reason);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not adopt session');
    } finally {
      setBusy(false);
    }
  };

  const cancelWaiting = async () => {
    if (busy()) return;
    setBusy(true);
    try {
      await app.handoff.cancelPendingAdopt(props.taskId);
    } finally {
      setBusy(false);
    }
  };

  return (
    <Show when={eligible()}>
      <span class={['inline-flex items-center shrink-0', props.class]}>
        <Show
          when={waiting()}
          fallback={
            <KPopover
              open={popoverOpen()}
              onOpenChange={(next) => {
                if (!next) closePopover();
              }}
              placement="bottom-end"
              gutter={8}
            >
              <KPopover.Anchor as="span" class="inline-flex items-center">
                <Tooltip text="Bring this observed session under Syre's management so you can reply here">
                  <button
                    type="button"
                    class="sy-btn sy-btn-sm"
                    data-testid="session-adopt"
                    disabled={busy()}
                    onClick={(ev) => void onAdoptClick(ev)}
                    aria-label="Adopt"
                  >
                    <Icon name="adopt" size={11} />
                    <Show when={!props.compact}>
                      <span>Adopt</span>
                    </Show>
                  </button>
                </Tooltip>
              </KPopover.Anchor>
              <KPopover.Portal>
                <KPopover.Content
                  role="dialog"
                  aria-label="Adopt session"
                  class="sy-menu sy-popover-panel z-50 outline-none w-[310px] p-3"
                >
                  <Show
                    when={conflict()}
                    fallback={
                      <Show when={error()}>
                        {(err) => (
                          <div class="space-y-2">
                            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">
                              {err()}
                            </p>
                            <div class="flex justify-end">
                              <button type="button" class="sy-btn sy-btn-sm" onClick={closePopover}>
                                Close
                              </button>
                            </div>
                          </div>
                        )}
                      </Show>
                    }
                  >
                    {(c) => (
                      <div class="space-y-2.5" data-testid="adopt-popover">
                        <Switch
                          fallback={
                            <>
                              <div class="fs-12 font-semibold text-[var(--sy-text)]">
                                Adopt running session?
                              </div>
                              <p class="m-0 fs-12 leading-relaxed text-[var(--sy-text-secondary)]">
                                This session is open in an idle CLI process (PID {c().pid}). Adopting
                                will close that process so Syre can resume the session exclusively.
                              </p>
                              <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                                Custom shell environment variables or CLI flags from the original
                                terminal won&apos;t carry over.
                              </p>
                              <Show when={error()}>
                                {(err) => (
                                  <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">
                                    {err()}
                                  </p>
                                )}
                              </Show>
                              <div class="flex justify-end gap-1.5 pt-0.5">
                                <button type="button" class="sy-btn sy-btn-sm" onClick={closePopover}>
                                  Cancel
                                </button>
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm sy-btn-primary"
                                  data-testid="adopt-confirm-idle"
                                  disabled={busy()}
                                  onClick={() => void confirmInterrupt()}
                                >
                                  Adopt
                                </button>
                              </div>
                            </>
                          }
                        >
                          <Match when={c().state === 'cannot_stop'}>
                            <div class="fs-12 font-semibold text-[var(--sy-text)]">
                              Close in its app first
                            </div>
                            <p class="m-0 fs-12 leading-relaxed text-[var(--sy-text-secondary)]">
                              {c().reason ||
                                'Close this session in its app or terminal first, then click Adopt.'}
                            </p>
                            <div class="flex justify-end">
                              <button type="button" class="sy-btn sy-btn-sm" onClick={closePopover}>
                                OK
                              </button>
                            </div>
                          </Match>
                          <Match when={isConflictBusy(c())}>
                            <div class="fs-12 font-semibold text-[var(--sy-text)]">
                              Session is still working
                            </div>
                            <p class="m-0 fs-12 leading-relaxed text-[var(--sy-text-secondary)]">
                              A turn is in progress in PID {c().pid}
                              <Show when={c().active_jobs}>
                                {(jobs) => (
                                  <>
                                    {' '}({jobs()} active background job{jobs() === 1 ? '' : 's'})
                                  </>
                                )}
                              </Show>
                              . Adopting now will terminate that CLI process and may lose in-flight
                              work.
                            </p>
                            <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
                              Custom shell environment variables or CLI flags from the original
                              terminal won&apos;t carry over.
                            </p>
                            <Show when={error()}>
                              {(err) => (
                                <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">
                                  {err()}
                                </p>
                              )}
                            </Show>
                            <div class="flex flex-wrap items-center justify-end gap-1.5 pt-0.5">
                              <button type="button" class="sy-btn sy-btn-sm" onClick={closePopover}>
                                Cancel
                              </button>
                              <Tooltip
                                text={`Stops the running CLI process (PID ${c().pid}) immediately — in-flight work in the current turn may be lost — and resumes the session in Syre.`}
                              >
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm sy-btn-danger"
                                  data-testid="adopt-interrupt"
                                  disabled={busy()}
                                  onClick={() => void confirmInterrupt()}
                                >
                                  Interrupt &amp; adopt
                                </button>
                              </Tooltip>
                              <Tooltip text="Waits for the current turn to finish (or the CLI to exit), then adopts automatically">
                                <button
                                  type="button"
                                  class="sy-btn sy-btn-sm sy-btn-primary"
                                  data-testid="adopt-when-idle"
                                  disabled={busy()}
                                  onClick={() => void confirmWhenIdle()}
                                >
                                  Adopt when idle
                                </button>
                              </Tooltip>
                            </div>
                          </Match>
                        </Switch>
                      </div>
                    )}
                  </Show>
                </KPopover.Content>
              </KPopover.Portal>
            </KPopover>
          }
        >
          <Tooltip text="Armed: will adopt automatically once this session becomes idle. Click to cancel.">
            <button
              type="button"
              class="sy-btn sy-btn-sm text-[#a9c9f7]"
              data-testid="adopt-waiting"
              disabled={busy()}
              onClick={() => void cancelWaiting()}
              aria-label="Cancel waiting to adopt"
            >
              <span
                class="sy-spinner shrink-0"
                style={{ width: '9px', height: '9px' }}
                aria-hidden="true"
              />
              <span>{props.compact ? 'Waiting…' : 'Waiting to adopt…'}</span>
              <Icon name="x" size={10} />
            </button>
          </Tooltip>
        </Show>
      </span>
    </Show>
  );
}

export default AdoptButton;
