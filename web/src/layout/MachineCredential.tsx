import { For, Match, Show, Switch, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../core/app-context';
import type { MachineCredentialInfo, MachineCredentialSource, Worker } from '../core/models/syre.models';
import { displayId } from '../shared/DisplayId';
import { timeAgo } from '../shared/duration';

const SOURCE_LABELS: Record<MachineCredentialSource, string> = {
  join: 'joined with a code',
  rotate: 'rotated by the hub',
  git: 'issued by the hub for git',
};

/** How the credential reached the machine, as the details line says it. */
export function credentialSourceLabel(src: MachineCredentialSource): string {
  return SOURCE_LABELS[src];
}

export interface MachineCredentialProps {
  worker: Worker;
  class?: string;
}

/**
 * Fleet → machine Details: the machine's own credential (SYR-RK9YD) and "Revoke
 * credential", which disconnects it at once; it can join again with a new code.
 */
export function MachineCredential(props: MachineCredentialProps) {
  const app = useApp();

  const [info, setInfo] = createSignal<MachineCredentialInfo | null>(null);
  const [error, setError] = createSignal('');
  const [confirming, setConfirming] = createSignal(false);
  const [busy, setBusy] = createSignal(false);
  const [notice, setNotice] = createSignal('');

  let loadSeq = 0;

  async function load(workerId: string): Promise<void> {
    const seq = ++loadSeq;
    try {
      const res = await app.api.getMachineCredential(workerId);
      if (seq !== loadSeq) return;
      setInfo(res);
      setError('');
    } catch (err) {
      if (seq !== loadSeq) return;
      setError(err instanceof Error ? err.message : 'Could not load the credential');
    }
  }

  // Keyed on the id through a memo: the worker is replaced on every heartbeat, and an effect
  // reruns its apply with its compute, which would blank the credential and read it again.
  const workerId = createMemo(() => props.worker.id);
  createEffect(
    workerId,
    (id) => {
      setInfo(null);
      setError('');
      setConfirming(false);
      setNotice('');
      if (id) void load(id);
    },
  );

  async function revoke(): Promise<void> {
    setBusy(true);
    try {
      const id = props.worker.id;
      await app.api.revokeMachineCredential(id);
      setConfirming(false);
      setNotice('Revoked. The machine was disconnected.');
      await load(id);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Could not revoke the credential');
    } finally {
      setBusy(false);
    }
  }

  return (
    <section
      class={['rounded-lg bg-[var(--sy-surface-1)] px-3 py-2.5 fs-11 space-y-2', props.class]}
      aria-labelledby="machine-credential-heading"
      data-testid="machine-credential"
    >
      <div class="flex items-center justify-between gap-2">
        <h4 id="machine-credential-heading" class="m-0 text-[var(--sy-text-muted)] font-normal">
          Credential
        </h4>
        <Show when={(info()?.active.length ?? 0) > 0 && !confirming()}>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-danger"
            onClick={() => setConfirming(true)}
            data-testid="revoke-credential"
          >
            Revoke credential
          </button>
        </Show>
      </div>

      <Switch>
        <Match when={info()}>
          {(i) => (
            <Show
              when={i().active.length > 0}
              fallback={
                <div class="text-[var(--sy-text)]" data-testid="credential-none">
                  No active credential. Join it again with a code from Add machine → Manual.
                </div>
              }
            >
              <For each={i().active}>
                {(c) => (
                  <div class="text-[var(--sy-text)]">
                    <span class="font-mono-ide">{displayId(c.sid)}</span>
                    <span class="text-[var(--sy-text-muted)]">
                      {' '}
                      · {credentialSourceLabel(c.source)} · issued {timeAgo(c.created_at) || 'never'} · last used{' '}
                      {timeAgo(c.last_used_at) || 'never'}
                    </span>
                  </div>
                )}
              </For>
            </Show>
          )}
        </Match>
        <Match when={error()}>
          {(err) => <div class="text-[var(--sy-red)]">{err()}</div>}
        </Match>
        <Match when={true}>
          <div class="text-[var(--sy-text-muted)]">Loading...</div>
        </Match>
      </Switch>

      <Show when={confirming()}>
        <div
          class="rounded-md bg-[var(--sy-red-soft)] p-2.5 space-y-2"
          role="alertdialog"
          aria-label="Confirm revoking the credential"
        >
          <p class="m-0 fs-11.5 text-[var(--sy-danger-fg)] leading-relaxed">
            Revoke the credential of &quot;{props.worker.name}&quot;? Its syred is disconnected right
            away and stays out until it joins again with a new code.
          </p>
          <div class="flex justify-end gap-2">
            <button
              type="button"
              class="sy-btn sy-btn-sm sy-btn-soft"
              onClick={() => setConfirming(false)}
              disabled={busy()}
            >
              Cancel
            </button>
            <button
              type="button"
              class="rounded-md bg-[var(--sy-red)] hover:bg-[var(--sy-red)]/85 disabled:opacity-50 px-3 py-1 fs-11 font-medium text-white cursor-pointer"
              onClick={() => void revoke()}
              disabled={busy()}
              data-testid="confirm-revoke-credential"
            >
              {busy() ? 'Revoking...' : 'Yes, revoke'}
            </button>
          </div>
        </div>
      </Show>

      <Show when={notice()}>
        {(msg) => (
          <div class="text-[#98dba5]" role="status">
            {msg()}
          </div>
        )}
      </Show>
    </section>
  );
}

export default MachineCredential;
