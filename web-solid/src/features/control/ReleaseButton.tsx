import { Show, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { KPopover } from '../../shared/Popover';
import { Tooltip } from '../../shared/Tooltip';

export interface ReleaseButtonProps {
  chatId: string;
  status?: string;
  hasAgentSession?: boolean;
  compact?: boolean;
  class?: string;
}

/**
 * Release button for managed Agent Chats (SYR-HY0DX): closes Syre's headless engine
 * so another client (CLI, IDE, desktop app) can safely open/resume the session.
 * Immediate when idle; inline confirmation popover when a turn is in progress.
 */
export function ReleaseButton(props: ReleaseButtonProps) {
  const app = useApp();
  const eligible = createMemo(() => !!props.hasAgentSession && (props.status ?? '') !== 'released');
  const [busy, setBusy] = createSignal(false);
  const [popoverOpen, setPopoverOpen] = createSignal(false);
  const [confirmBusy, setConfirmBusy] = createSignal(false);
  const [error, setError] = createSignal('');

  const closePopover = () => {
    setPopoverOpen(false);
    setConfirmBusy(false);
    setError('');
  };

  const onReleaseClick = async (ev: MouseEvent) => {
    ev.stopPropagation();
    if (busy()) return;
    setBusy(true);
    setError('');
    setConfirmBusy(false);
    try {
      const res = await app.handoff.release(props.chatId, false);
      if (res.conflict) {
        setConfirmBusy(true);
        setPopoverOpen(true);
      } else {
        closePopover();
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not release session');
      setPopoverOpen(true);
    } finally {
      setBusy(false);
    }
  };

  const confirmForceRelease = async () => {
    if (busy()) return;
    setBusy(true);
    setError('');
    try {
      await app.handoff.release(props.chatId, true);
      closePopover();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not release session');
    } finally {
      setBusy(false);
    }
  };

  return (
    <Show when={eligible()}>
      <span class={['inline-flex items-center shrink-0', props.class]}>
        <KPopover
          open={popoverOpen()}
          onOpenChange={(next) => {
            if (!next) closePopover();
          }}
          placement="bottom-end"
          gutter={8}
        >
          <KPopover.Anchor as="span" class="inline-flex items-center">
            <Tooltip text="Release session so another tool can resume it">
              <button
                type="button"
                class={props.compact ? 'sy-icon-btn' : 'sy-btn sy-btn-sm'}
                data-testid="session-release-chat"
                disabled={busy()}
                onClick={(ev) => void onReleaseClick(ev)}
                aria-label="Release session"
              >
                <Icon name="release" size={props.compact ? 18 : 14} />
                <Show when={!props.compact}>
                  <span>Release</span>
                </Show>
              </button>
            </Tooltip>
          </KPopover.Anchor>
          <KPopover.Portal>
            <KPopover.Content
              role="dialog"
              aria-label="Release session"
              class="sy-menu sy-popover-panel z-50 outline-none w-[280px] p-3"
            >
              <div class="space-y-2.5" data-testid="release-popover">
                <Show
                  when={confirmBusy()}
                  fallback={
                    <Show when={error()}>
                      {(err) => (
                        <>
                          <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">
                            {err()}
                          </p>
                          <div class="flex justify-end">
                            <button type="button" class="sy-btn sy-btn-sm" onClick={closePopover}>
                              Close
                            </button>
                          </div>
                        </>
                      )}
                    </Show>
                  }
                >
                  <div class="fs-12 font-semibold text-[var(--sy-text)]">
                    Stop turn and release?
                  </div>
                  <p class="m-0 fs-12 leading-relaxed text-[var(--sy-text-secondary)]">
                    A turn is still in progress. Releasing now will stop it and close Syre&apos;s
                    engine so another tool can open this session.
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
                      class="sy-btn sy-btn-sm sy-btn-danger"
                      data-testid="release-force-confirm"
                      disabled={busy()}
                      onClick={() => void confirmForceRelease()}
                    >
                      Stop &amp; release
                    </button>
                  </div>
                </Show>
              </div>
            </KPopover.Content>
          </KPopover.Portal>
        </KPopover>
      </span>
    </Show>
  );
}

export default ReleaseButton;
