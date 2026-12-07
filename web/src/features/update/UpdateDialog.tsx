import { For, Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { UpdateMachine } from '../../core/models/update.models';
import { busyLine, clock } from '../../core/state/update.store';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { safeHttpUrl } from '../../shared/safe-url';

/** One line for a machine's update state. */
export function machineLine(m: UpdateMachine, current: string): string {
  switch (m.state) {
    case 'current':
      return `On ${current}`;
    case 'offline':
      return m.version
        ? `Offline (${m.version}); updates when it reconnects`
        : 'Offline; updates when it reconnects';
    case 'waiting': {
      const busy = busyLine(m);
      return busy ? `Waiting to update: ${busy}` : 'Updates in a moment';
    }
    case 'updating':
      if (m.total && m.done) {
        return `${m.detail || 'Downloading'} ${Math.min(100, Math.round((m.done / m.total) * 100))}%`;
      }
      return m.detail || 'Updating';
    case 'restarting':
      return m.detail || 'Restarting on the new version';
    case 'failed':
      return m.detail || 'The update failed; it is tried again later';
    case 'unsupported':
      return m.detail || 'Cannot update itself';
  }
}

function stateDotClass(state: string): string {
  switch (state) {
    case 'current':
      return 'bg-[var(--sy-green)]';
    case 'failed':
      return 'bg-[var(--sy-red)]';
    case 'offline':
    case 'unsupported':
      return 'bg-[var(--sy-text-muted)]';
    default:
      return 'bg-[var(--sy-amber)]';
  }
}

export interface UpdateDialogProps {
  /** Controlled open state; defaults to `true` when conditionally rendered. */
  open?: boolean;
  onClose: () => void;
}

/**
 * Check for Updates… (SYR-AXR9K). Opening it checks syre.dev at once. Updates are
 * mandatory: there is no Skip, only Update now or letting busy machines finish first
 * (until the deadline). Reached from the Syre menu (macOS), the tray (Windows, Linux),
 * ⌘K, Settings and `/updates`.
 */
export function UpdateDialog(props: UpdateDialogProps) {
  const app = useApp();

  const [settingsOpen, setSettingsOpen] = createSignal(false);
  const [deadline, setDeadline] = createSignal(10);
  const [autoResume, setAutoResume] = createSignal(true);

  const st = () => app.updates.status();

  const machines = createMemo(() => {
    const ms = st()?.machines ?? [];
    // Machines an update concerns first, then the rest by name.
    const rank = (m: UpdateMachine) => (m.state === 'current' ? 2 : m.state === 'offline' ? 1 : 0);
    return [...ms].sort((a, b) => rank(a) - rank(b) || a.name.localeCompare(b.name));
  });

  const checking = createMemo(() => st()?.phase === 'checking' || st()?.phase === 'downloading');

  const downloadPct = createMemo(() => {
    const s = st();
    return s?.total ? Math.min(100, Math.round(((s.done ?? 0) / s.total) * 100)) : 5;
  });

  const countdown = createMemo(() => clock(app.updates.secondsLeft()));

  /** Update now does something: the hub is behind and can update, or machines wait. */
  const canUpdateNow = createMemo(() => {
    const s = st();
    if (!s) return false;
    if (s.phase === 'restarting' || s.phase === 'downloading' || s.phase === 'checking') {
      return false;
    }
    const hubBehind = s.available && s.updatable && s.phase !== 'unsupported';
    return (
      hubBehind ||
      app.updates.pending().some((m) => m.state === 'waiting' || m.state === 'failed')
    );
  });

  onSettled(() => {
    // Opening the dialog checks at once.
    void app.updates.load().then(() => app.updates.check());
  });

  function toggleSettings(): void {
    const s = st()?.settings;
    if (s) {
      setDeadline(s.deadline_minutes);
      setAutoResume(s.auto_resume);
    }
    setSettingsOpen((v) => !v);
  }

  async function saveSettings(): Promise<void> {
    await app.updates.saveSettings({
      deadline_minutes: Math.max(0, Math.round(deadline() || 0)),
      auto_resume: autoResume(),
    });
    if (!app.updates.error()) setSettingsOpen(false);
  }

  return (
    <ModalDialog
      open={props.open ?? true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="sy-update-title"
      panelClass="w-full max-w-lg rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 space-y-4 shadow-[var(--sy-shadow-popover)]"
    >
      <div data-dialog-header="" class="flex items-start gap-3">
        <span class="mt-0.5 text-[var(--sy-blue)]">
          <Icon name="release" size={16} />
        </span>
        <div class="flex-1 min-w-0">
          <h2 id="sy-update-title" class="fs-14 font-semibold text-[var(--sy-text)]">
            Software update
          </h2>
          <p class="fs-12 text-[var(--sy-text-secondary)]" data-testid="update-current">
            Syre {st()?.current || '…'} is running.
          </p>
        </div>
        <button
          type="button"
          class="sy-icon-btn sy-icon-btn-sm"
          aria-label="Close"
          onClick={() => props.onClose()}
        >
          <Icon name="close" size={13} />
        </button>
      </div>

      <div
        class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-3 space-y-2"
        role="status"
        aria-live="polite"
        data-testid="update-state"
      >
        <Switch
          fallback={<div class="fs-12.5 text-[var(--sy-text-secondary)]">Checking for updates…</div>}
        >
          <Match when={st()?.phase === 'checking'}>
            <div class="flex items-center gap-2.5 fs-12.5 text-[var(--sy-text-secondary)]">
              <span class="sy-spinner" style={{ width: '13px', height: '13px' }} />
              <span>Checking syre.dev for a newer version…</span>
            </div>
          </Match>
          <Match when={st()?.phase === 'downloading'}>
            <div class="space-y-1.5">
              <div class="fs-12.5 text-[var(--sy-text)]">
                {st()?.detail || `Downloading Syre ${st()?.latest ?? ''}`}
              </div>
              <div class="h-1.5 rounded-full bg-[var(--sy-surface-3)] overflow-hidden">
                <div
                  class="h-full bg-[var(--sy-blue)] transition-[width]"
                  style={{ width: `${downloadPct()}%` }}
                />
              </div>
            </div>
          </Match>
          <Match when={st()?.phase === 'restarting'}>
            <div class="flex items-center gap-2.5 fs-12.5 text-[var(--sy-text)]">
              <span class="sy-spinner" style={{ width: '13px', height: '13px' }} />
              <span>
                {st()?.detail || 'Restarting Syre on the new version'}. This page reconnects by
                itself.
              </span>
            </div>
          </Match>
          <Match when={st()?.phase === 'up_to_date'}>
            <div class="flex items-center gap-2 fs-12.5 text-[var(--sy-text)]">
              <span class="text-[var(--sy-green)]">
                <Icon name="check-circle" size={14} />
              </span>
              <span>Syre is up to date.</span>
            </div>
          </Match>
          <Match when={st()?.phase === 'no_release'}>
            <div class="fs-12.5 text-[var(--sy-text-secondary)]">
              No Syre release has been published on syre.dev yet.
            </div>
          </Match>
          <Match when={st()?.phase === 'unsupported'}>
            <div class="space-y-1">
              <div class="fs-12.5 text-[var(--sy-text)]">Syre {st()?.latest} is available.</div>
              <div class="fs-12 text-[var(--sy-text-secondary)]">{st()?.detail}</div>
            </div>
          </Match>
          <Match when={st()?.phase === 'failed'}>
            <div class="flex items-start gap-2 fs-12.5 text-[var(--sy-text)]">
              <span class="mt-0.5 text-[var(--sy-red)]">
                <Icon name="alert" size={14} />
              </span>
              <span>{st()?.error}</span>
            </div>
          </Match>
        </Switch>

        <Show when={st()?.latest && st()?.available && st()?.notes_url ? st() : undefined}>
          {(s) => (
            <a
              class="fs-12 text-[var(--sy-blue)] hover:underline"
              href={safeHttpUrl(s().notes_url)}
              target="_blank"
              rel="noopener noreferrer"
            >
              What&apos;s new in {s().latest}
            </a>
          )}
        </Show>
      </div>

      <Show when={machines().length > 0}>
        <div class="space-y-1.5" data-testid="update-machines">
          <div class="fs-11.5 font-semibold uppercase tracking-wide text-[var(--sy-text-muted)]">
            Machines
          </div>
          <ul class="space-y-1">
            <For each={machines()} keyed={(m) => m.worker_id}>
              {(m) => (
                <li class="flex items-start gap-2 fs-12.5" data-state={m().state}>
                  <span
                    class={['mt-1.5 h-2 w-2 rounded-full shrink-0', stateDotClass(m().state)]}
                  />
                  <span class="font-medium text-[var(--sy-text)] shrink-0">{m().name}</span>
                  <span class="text-[var(--sy-text-secondary)] min-w-0">
                    {machineLine(m(), st()?.current ?? '')}
                    <Show when={m().queued}>
                      {(q) => (
                        <span>
                          {' '}
                          · {q()} message{q() === 1 ? '' : 's'} waiting
                        </span>
                      )}
                    </Show>
                  </span>
                </li>
              )}
            </For>
          </ul>
        </div>
      </Show>

      <Show when={app.updates.closed().length > 0 && st()?.deadline}>
        <p class="fs-12 text-[var(--sy-text-secondary)]" data-testid="update-deadline">
          Busy machines finish their current work first and update when idle, at the latest in{' '}
          {countdown()}. New work for them waits until they are back.
        </p>
      </Show>

      <Show when={settingsOpen()}>
        <div
          class="rounded-[var(--sy-radius-md)] border border-[var(--sy-hairline)] p-3 space-y-2.5 fs-12.5"
          data-testid="update-settings"
        >
          <label class="flex items-center gap-2">
            <span class="flex-1">Update busy machines anyway after</span>
            <input
              type="number"
              min="0"
              max="1440"
              class="sy-field sy-field-sm w-20"
              value={deadline()}
              onInput={(e) => setDeadline(Number(e.currentTarget.value))}
            />
            <span>minutes</span>
          </label>
          <label class="flex items-center gap-2">
            <input
              type="checkbox"
              checked={autoResume()}
              onChange={(e) => setAutoResume(e.currentTarget.checked)}
            />
            <span>Interrupted chats continue on their own after an update</span>
          </label>
          <div class="flex justify-end">
            <button
              type="button"
              class="sy-btn sy-btn-sm"
              disabled={app.updates.busy()}
              onClick={() => void saveSettings()}
            >
              Save
            </button>
          </div>
        </div>
      </Show>

      <Show when={app.updates.error()}>
        {(err) => <p class="fs-12 text-[var(--sy-red)]">{err()}</p>}
      </Show>

      <div class="flex items-center gap-1.5 pt-1">
        <button
          type="button"
          class="sy-btn sy-btn-sm sy-btn-soft"
          data-testid="update-settings-toggle"
          onClick={toggleSettings}
        >
          Settings
        </button>
        <span class="flex-1" />
        <button
          type="button"
          class="sy-btn sy-btn-sm"
          data-testid="update-check"
          disabled={checking()}
          onClick={() => void app.updates.check()}
        >
          Check again
        </button>
        <Show
          when={canUpdateNow()}
          fallback={
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-primary"
              onClick={() => props.onClose()}
            >
              Done
            </button>
          }
        >
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-primary"
            data-testid="update-now"
            disabled={app.updates.busy()}
            onClick={() => void app.updates.updateNow()}
          >
            Update now
          </button>
        </Show>
      </div>
    </ModalDialog>
  );
}

export default UpdateDialog;
