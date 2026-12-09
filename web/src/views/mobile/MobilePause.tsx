import { Show, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';

export interface MobilePauseProps {
  class?: string;
}

/**
 * The phone's emergency brake: a small, quiet "Emergency: pause everything" link at the
 * bottom of the inbox, behind a confirmation sheet whose default is Cancel. Like an
 * emergency number: comforting to see, rarely used. Resume needs no confirmation.
 */
export function MobilePause(props: MobilePauseProps) {
  const app = useApp();
  const [confirming, setConfirming] = createSignal(false);

  const machines = createMemo(() => {
    const n = app.fleet.onlineWorkersCount();
    return n === 1 ? '1 machine' : `${n} machines`;
  });

  const confirm = async () => {
    setConfirming(false);
    await app.control.pauseEverything();
  };

  return (
    <div class={['block', props.class]}>
      <Show
        when={app.control.paused()}
        fallback={
          <button
            type="button"
            class="w-full h-[44px] bg-transparent border-0 fs-12.5 font-medium text-[var(--sy-text-muted)] cursor-pointer rounded-[var(--sy-radius-md)] sy-focusable"
            data-testid="mobile-pause"
            onClick={() => setConfirming(true)}
          >
            ❚❚ Emergency: pause everything
          </button>
        }
      >
        <button
          type="button"
          class="sy-btn w-full h-[44px] text-[var(--sy-violet)] bg-[var(--sy-violet-soft)]"
          data-testid="mobile-resume"
          disabled={app.control.busy.has('fleet')}
          onClick={() => void app.control.resumeEverything()}
        >
          <Icon name="play" size={12} />
          Resume everything
        </button>
      </Show>

      <ModalDialog
        open={confirming()}
        onOpenChange={(next) => setConfirming(next)}
        align="sheet"
        labelledBy="sy-mpause-title"
        describedBy="sy-mpause-body"
        panelClass="w-full p-5 pb-7"
      >
        <h2 id="sy-mpause-title" class="m-0 mt-3 fs-16 font-semibold text-[var(--sy-text)]">
          Pause everything?
        </h2>
        <p
          id="sy-mpause-body"
          class="mt-1.5 mb-0 fs-13.5 leading-relaxed text-[var(--sy-text-secondary)]"
        >
          Suspends all agent work on {machines()} and stops dispatching until you resume. Nothing is
          lost, and agents are told you paused them.
        </p>
        <div class="grid gap-2 mt-4">
          <button
            type="button"
            class="sy-btn h-[44px] bg-[var(--sy-red)] !text-[#1e0b0b] font-semibold"
            data-testid="mobile-pause-confirm"
            onClick={() => void confirm()}
          >
            Pause everything
          </button>
          <button
            type="button"
            class="sy-btn h-[44px] sy-btn-soft"
            data-testid="mobile-pause-cancel"
            data-dialog-focus=""
            onClick={() => setConfirming(false)}
          >
            Cancel
          </button>
        </div>
      </ModalDialog>
    </div>
  );
}

export default MobilePause;
