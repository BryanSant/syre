import { Popover as KPopover } from '@kobalte/core/popover';
import { Show, createEffect, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { AdoptObservedResult } from '../../core/models/control.models';
import { Icon } from '../../shared/Icon';
import { Tooltip } from '../../shared/Tooltip';

export interface ReleasedBannerProps {
  chatId: string;
  sessionId?: string;
  cwd?: string;
  class?: string;
}

/**
 * Post-Release banner shown in place of the chat composer when a session has been
 * released from Syre (SYR-HY0DX). Shows the Session ID and working directory for
 * external clients, an optional copyable CLI resume hint, and a Re-adopt button.
 */
export function ReleasedBanner(props: ReleasedBannerProps) {
  const app = useApp();

  const [copied, setCopied] = createSignal<'sid' | 'cmd' | null>(null);
  const [busy, setBusy] = createSignal(false);
  const [conflictOpen, setConflictOpen] = createSignal(false);
  const [conflict, setConflict] = createSignal<AdoptObservedResult | null>(null);
  const [error, setError] = createSignal('');

  let copyTimer: ReturnType<typeof setTimeout> | null = null;

  const hint = createMemo(() => app.handoff.releaseHint(props.chatId));
  const effectiveSessionId = createMemo(() => hint()?.session_id || props.sessionId || '');
  const effectiveCwd = createMemo(() => hint()?.cwd || props.cwd || '');
  const cliCommand = createMemo(() => hint()?.cli_command || '');

  createEffect(
    () => props.chatId,
    (id) => {
      if (id) void app.handoff.ensureReleaseHint(id);
    },
  );

  onSettled(() => () => {
    if (copyTimer) {
      clearTimeout(copyTimer);
      copyTimer = null;
    }
  });

  const closeConflict = () => {
    setConflictOpen(false);
    setConflict(null);
    setError('');
  };

  const copy = async (kind: 'sid' | 'cmd', text: string) => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(kind);
      if (copyTimer) clearTimeout(copyTimer);
      copyTimer = setTimeout(() => {
        copyTimer = null;
        setCopied((cur) => (cur === kind ? null : cur));
      }, 1600);
    } catch {
      // ignore clipboard denial
    }
  };

  const onReadopt = async (ev: MouseEvent) => {
    ev.preventDefault();
    ev.stopPropagation();
    if (busy()) return;
    setBusy(true);
    setError('');
    setConflict(null);
    try {
      const res = await app.handoff.readopt(props.chatId, 'auto');
      if (res.state === 'adopted') {
        closeConflict();
      } else {
        setConflict(res);
        setConflictOpen(true);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not re-adopt session');
      setConflictOpen(true);
    } finally {
      setBusy(false);
    }
  };

  const forceReadopt = async () => {
    if (busy()) return;
    setBusy(true);
    setError('');
    try {
      const res = await app.handoff.readopt(props.chatId, 'interrupt');
      if (res.state === 'adopted') {
        closeConflict();
      } else {
        setConflict(res);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not re-adopt session');
    } finally {
      setBusy(false);
    }
  };

  return (
    <div
      class={[
        'rounded-[var(--sy-radius-xl)] border border-[var(--sy-hairline)] bg-[var(--sy-surface-2)] px-4 py-3 space-y-2.5',
        props.class,
      ]}
      data-testid="chat-released-banner"
    >
      <div class="flex flex-wrap items-start gap-2">
        <Icon name="release" size={14} class="mt-0.5 text-[var(--sy-text-muted)] shrink-0" />
        <div class="flex-1 min-w-0">
          <div class="fs-12.5 font-semibold text-[var(--sy-text)]">Released from Syre</div>
          <p class="m-0 fs-12 text-[var(--sy-text-secondary)]">
            Syre closed its engine for this session so another client (CLI, IDE, desktop app) can
            safely open it.
          </p>
        </div>

        <KPopover
          open={conflictOpen()}
          onOpenChange={(next) => {
            if (!next) closeConflict();
          }}
          placement="top-end"
          gutter={8}
        >
          <Tooltip text="Bring this session back under Syre's management">
            <KPopover.Anchor as="span" class="inline-flex">
              <button
                type="button"
                class="sy-btn sy-btn-sm sy-btn-primary shrink-0"
                data-testid="chat-readopt"
                disabled={busy()}
                onClick={(ev) => void onReadopt(ev)}
              >
                <Icon name="adopt" size={11} />
                <span>Re-adopt</span>
              </button>
            </KPopover.Anchor>
          </Tooltip>
          <KPopover.Portal>
            <KPopover.Content
              data-kb-top-layer=""
              role="dialog"
              aria-label="Re-adopt session"
              class="sy-menu sy-menu-up z-50 outline-none w-[300px] max-w-[calc(100vw-16px)] p-3"
            >
              <Show
                when={conflict()}
                fallback={
                  <Show when={error()}>
                    {(msg) => (
                      <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">
                        {msg()}
                      </p>
                    )}
                  </Show>
                }
              >
                {(c) => (
                  <div class="space-y-2">
                    <Show
                      when={c().state === 'cannot_stop'}
                      fallback={
                        <>
                          <div class="fs-12 font-semibold text-[var(--sy-text)]">
                            Session open in PID {c().pid}
                          </div>
                          <p class="m-0 fs-12 text-[var(--sy-text-secondary)]">
                            Another CLI process (PID {c().pid}) opened this session. Re-adopting now
                            will stop it and resume in Syre.
                          </p>
                          <div class="flex justify-end gap-1.5">
                            <button type="button" class="sy-btn sy-btn-sm" onClick={closeConflict}>
                              Cancel
                            </button>
                            <button
                              type="button"
                              class="sy-btn sy-btn-sm sy-btn-danger"
                              data-testid="readopt-interrupt"
                              disabled={busy()}
                              onClick={() => void forceReadopt()}
                            >
                              Stop &amp; re-adopt
                            </button>
                          </div>
                        </>
                      }
                    >
                      <div class="fs-12 font-semibold text-[var(--sy-text)]">Open in another app</div>
                      <p class="m-0 fs-12 text-[var(--sy-text-secondary)]">
                        {c().reason ||
                          'Close this session in its app or terminal first, then click Re-adopt.'}
                      </p>
                      <div class="flex justify-end">
                        <button type="button" class="sy-btn sy-btn-sm" onClick={closeConflict}>
                          OK
                        </button>
                      </div>
                    </Show>
                  </div>
                )}
              </Show>
            </KPopover.Content>
          </KPopover.Portal>
        </KPopover>
      </div>

      <div class="flex flex-wrap items-center gap-x-4 gap-y-1 fs-11.5 text-[var(--sy-text-secondary)]">
        <Show when={effectiveSessionId()}>
          {(sid) => (
            <span class="inline-flex items-center gap-1.5 min-w-0">
              <span class="text-[var(--sy-text-muted)]">Session</span>
              <code
                class="font-mono-ide text-[var(--sy-text)] truncate max-w-[240px]"
                data-testid="released-session-id"
              >
                {sid()}
              </code>
              <Tooltip text={copied() === 'sid' ? 'Copied' : 'Copy session ID'}>
                <button
                  type="button"
                  class="sy-icon-btn sy-icon-btn-sm"
                  aria-label="Copy session ID"
                  onClick={() => void copy('sid', sid())}
                >
                  <Icon name={copied() === 'sid' ? 'check' : 'copy'} size={11} />
                </button>
              </Tooltip>
            </span>
          )}
        </Show>
        <Show when={effectiveCwd()}>
          {(dir) => (
            <span class="inline-flex items-center gap-1.5 min-w-0">
              <span class="text-[var(--sy-text-muted)]">Folder</span>
              <code
                class="font-mono-ide text-[var(--sy-text)] truncate max-w-[280px]"
                title={dir()}
              >
                {dir()}
              </code>
            </span>
          )}
        </Show>
      </div>

      <Show when={cliCommand()}>
        {(cmd) => (
          <div class="space-y-1">
            <div class="fs-11 text-[var(--sy-text-muted)]">To continue in a terminal:</div>
            <div class="flex items-center gap-2 rounded-[var(--sy-radius-md)] bg-[var(--sy-bg-canvas)]/70 border border-[var(--sy-hairline)] px-2.5 py-1.5">
              <code
                class="flex-1 min-w-0 font-mono-ide fs-11.5 text-[var(--sy-text)] overflow-x-auto whitespace-nowrap"
                data-testid="released-cli-command"
              >
                {cmd()}
              </code>
              <button
                type="button"
                class="sy-btn sy-btn-sm shrink-0"
                data-testid="copy-release-command"
                onClick={() => void copy('cmd', cmd())}
              >
                <Icon name={copied() === 'cmd' ? 'check' : 'copy'} size={11} />
                <span>{copied() === 'cmd' ? 'Copied' : 'Copy'}</span>
              </button>
            </div>
          </div>
        )}
      </Show>
    </div>
  );
}

export default ReleasedBanner;
