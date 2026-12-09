import { Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { Tooltip } from '../../shared/Tooltip';

/** "10:42" today, "Nov 3 10:42" otherwise. */
export function shortWhen(iso: string | undefined): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (isNaN(d.getTime())) return '';
  const time = d.toLocaleTimeString([], { hour12: false, hour: '2-digit', minute: '2-digit' });
  return d.toDateString() === new Date().toDateString()
    ? time
    : `${d.toLocaleDateString([], { month: 'short', day: 'numeric' })} ${time}`;
}

export interface PauseEverythingProps {
  class?: string;
}

/**
 * Fleet-wide Pause everything: an emergency control that stays visible in the top bar but
 * is deliberately quiet, and asks for confirmation (Cancel is the default) because it is
 * almost never what the user wants. It stops dispatching and suspends running managed work.
 * While paused it turns into Resume, which needs no confirmation.
 */
export function PauseEverything(props: PauseEverythingProps) {
  const app = useApp();
  const [confirming, setConfirming] = createSignal(false);
  const [confirmingStop, setConfirmingStop] = createSignal(false);
  const [stopGraceS, setStopGraceS] = createSignal(10);

  const machines = createMemo(() => {
    const n = app.fleet.onlineWorkersCount();
    return n === 1 ? '1 machine' : `${n} machines`;
  });

  const openStopConfirm = () => {
    setStopGraceS(10);
    setConfirmingStop(true);
  };

  const confirmPause = async () => {
    setConfirming(false);
    await app.control.pauseEverything();
  };

  const confirmStop = async () => {
    const grace = stopGraceS();
    setConfirmingStop(false);
    await app.control.stopEverything(grace);
  };

  return (
    <span class={['inline-flex items-center gap-1', props.class]}>
      <Show
        when={app.control.paused()}
        fallback={
          <Tooltip text="Emergency pause: suspend all agent work and stop dispatching (asks first)">
            <button
              type="button"
              class="sy-btn sy-btn-sm text-[var(--sy-text-muted)]"
              data-testid="pause-everything"
              disabled={app.control.busy.has('fleet')}
              onClick={() => setConfirming(true)}
              aria-label="Pause everything"
            >
              <Icon name="pause" size={11} />
              <span class="hidden lg:inline">Pause all</span>
            </button>
          </Tooltip>
        }
      >
        <Tooltip text="Resume what Pause everything suspended and start dispatching again">
          <button
            type="button"
            class="sy-btn sy-btn-sm text-[var(--sy-violet)] bg-[var(--sy-violet-soft)]"
            data-testid="resume-everything"
            disabled={app.control.busy.has('fleet')}
            onClick={() => void app.control.resumeEverything()}
            aria-label="Resume everything"
          >
            <Icon name="play" size={11} />
            <span class="hidden sm:inline">Resume</span>
          </button>
        </Tooltip>
      </Show>

      <Tooltip text="Gracefully stop all running sessions with a grace period and stop dispatching (asks first)">
        <button
          type="button"
          class="sy-btn sy-btn-sm text-[var(--sy-text-muted)]"
          data-testid="stop-everything"
          disabled={app.control.busy.has('fleet')}
          onClick={openStopConfirm}
          aria-label="Stop everything"
        >
          <Icon name="stop" size={10} />
          <span class="hidden lg:inline">Stop…</span>
        </button>
      </Tooltip>

      <ModalDialog
        open={confirming()}
        onOpenChange={(next) => setConfirming(next)}
        labelledBy="pause-confirm-title"
        describedBy="pause-confirm-body"
        panelClass="w-full max-w-[420px] p-5"
      >
        <h2 id="pause-confirm-title" class="fs-15 font-semibold text-[var(--sy-text)] m-0">
          Pause everything?
        </h2>
        <p id="pause-confirm-body" class="mt-2 mb-0 fs-13 leading-relaxed text-[var(--sy-text-secondary)]">
          This suspends every running agent session and terminal on {machines()} and stops new work
          from being dispatched until you press Resume. Nothing is lost, and agents are told you paused them.
        </p>
        <div class="mt-5 flex justify-end gap-2">
          <button
            type="button"
            class="sy-btn"
            data-testid="pause-cancel"
            data-dialog-focus=""
            onClick={() => setConfirming(false)}
          >
            Cancel
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-danger"
            data-testid="pause-confirm"
            onClick={() => void confirmPause()}
          >
            Pause everything
          </button>
        </div>
      </ModalDialog>

      <ModalDialog
        open={confirmingStop()}
        onOpenChange={(next) => setConfirmingStop(next)}
        labelledBy="stop-fleet-title"
        describedBy="stop-fleet-body"
        panelClass="w-full max-w-[440px] p-5"
      >
        <h2 id="stop-fleet-title" class="fs-15 font-semibold text-[var(--sy-text)] m-0">
          Stop everything?
        </h2>
        <p id="stop-fleet-body" class="mt-2 mb-0 fs-13 leading-relaxed text-[var(--sy-text-secondary)]">
          This stops dispatching and sends a graceful interrupt to every running session on {machines()},
          waiting for the grace period before forcefully killing any remaining processes.
        </p>
        <label class="mt-4 flex items-center justify-between gap-3 fs-12.5 text-[var(--sy-text-secondary)]">
          <span>Grace period</span>
          <select
            class="sy-field sy-field-sm"
            data-testid="stop-fleet-grace"
            value={String(stopGraceS())}
            onChange={(ev) => setStopGraceS(Number(ev.currentTarget.value))}
          >
            <option value="5">5 seconds</option>
            <option value="10">10 seconds (default)</option>
            <option value="30">30 seconds</option>
            <option value="60">60 seconds</option>
            <option value="300">300 seconds (max)</option>
          </select>
        </label>
        <div class="mt-5 flex justify-end gap-2">
          <button
            type="button"
            class="sy-btn"
            data-testid="stop-fleet-cancel"
            data-dialog-focus=""
            onClick={() => setConfirmingStop(false)}
          >
            Cancel
          </button>
          <button
            type="button"
            class="sy-btn sy-btn-danger"
            data-testid="stop-fleet-confirm"
            onClick={() => void confirmStop()}
          >
            Stop everything
          </button>
        </div>
      </ModalDialog>
    </span>
  );
}

/** Banner shown under the top bar while the fleet is paused. */
export function PausedBanner() {
  const app = useApp();
  const [dismissedErr, setDismissedErr] = createSignal('');

  createEffect(
    () => app.control.error(),
    (err) => {
      if (!err) setDismissedErr('');
    },
  );

  const visibleError = createMemo(() => {
    const err = app.control.error();
    return err && err !== dismissedErr() ? err : '';
  });

  const who = createMemo(() => {
    const p = app.control.pause();
    const by = p.paused_by ? ` by ${p.paused_by}` : '';
    const at = shortWhen(p.paused_at);
    return `${by}${at ? ` at ${at}` : ''}`;
  });

  return (
    <>
      <Show when={app.control.paused()}>
        <div
          role="status"
          data-testid="paused-banner"
          class="flex items-center gap-2 px-3.5 py-1.5 bg-[var(--sy-violet-soft)] fs-12 text-[var(--sy-violet)] shrink-0"
        >
          <Icon name="pause" size={12} />
          <span class="flex-1 min-w-0 truncate">
            <strong class="font-semibold">Everything is paused.</strong>
            {' '}No new work is dispatched and running sessions are suspended{who()}.
          </span>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft"
            disabled={app.control.busy.has('fleet')}
            onClick={() => void app.control.resumeEverything()}
          >
            <Icon name="play" size={10} />
            Resume
          </button>
        </div>
      </Show>
      <Show when={visibleError()}>
        {(err) => (
          <div
            role="alert"
            class="flex items-center gap-2 px-3.5 py-1.5 bg-[var(--sy-red-soft)] fs-12 text-[var(--sy-red)] shrink-0"
            data-testid="control-error"
          >
            <Icon name="alert" size={12} />
            <span class="flex-1 min-w-0 truncate">{err()}</span>
            <button
              type="button"
              class="sy-icon-btn sy-icon-btn-sm"
              aria-label="Dismiss"
              onClick={() => setDismissedErr(err())}
            >
              <Icon name="close" size={11} />
            </button>
          </div>
        )}
      </Show>
    </>
  );
}

export default PauseEverything;
