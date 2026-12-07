import { For, Show, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import { Icon } from '../../shared/Icon';
import { ago } from '../auth/devices-logic';
import { SSH_KEY_HINT } from './githost';
import type { GitSsh, SshKey } from './githost.models';

/**
 * Settings → Devices, "Git over SSH": whether the hub serves its hosted repos over SSH
 * (and the host key's fingerprint to check on first connect), and the public keys people
 * sign git in with. Machines need none: they use their fleet identity.
 */
export function GitSshKeys() {
  const app = useApp();
  const [ssh, setSsh] = createSignal<GitSsh | null>(null);
  const [keys, setKeys] = createSignal<SshKey[]>([]);
  const [draftKey, setDraftKey] = createSignal('');
  const [draftName, setDraftName] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');

  const message = (err: unknown) => (err instanceof Error ? err.message : String(err));

  onSettled(() => {
    Promise.all([app.githostApi.ssh(), app.githostApi.listKeys()])
      .then(([s, k]) => {
        setSsh(s);
        setKeys(k);
      })
      .catch((err: unknown) => setError(message(err)));
  });

  const run = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError('');
    try {
      await fn();
    } catch (err) {
      setError(message(err));
    } finally {
      setBusy(false);
    }
  };

  const add = async (ev: SubmitEvent) => {
    ev.preventDefault();
    const key = draftKey().trim();
    const name = draftName().trim();
    if (busy() || !key) return;
    await run(async () => {
      const k = await app.githostApi.addKey(name, key);
      setKeys((cur) => [...cur, k]);
      setDraftKey('');
      setDraftName('');
    });
  };

  const remove = (k: SshKey) =>
    run(async () => {
      await app.githostApi.deleteKey(k.id);
      setKeys((cur) => cur.filter((x) => x.id !== k.id));
    });

  return (
    <section class="mt-5" data-testid="git-ssh-keys" aria-labelledby="git-ssh-title">
      <h3 id="git-ssh-title" class="m-0 mb-1 fs-13 font-semibold text-[var(--sy-text)]">
        Git over SSH
      </h3>
      <Show when={ssh()}>
        {(s) => (
          <Show
            when={s().enabled}
            fallback={
              <p class="m-0 mb-2 fs-11.5 text-[var(--sy-text-muted)]" data-testid="git-ssh-off">
                Off. Set <code class="font-mono-ide">ssh_listen</code> under{' '}
                <code class="font-mono-ide">[git]</code> in hub.toml (for example{' '}
                <code class="font-mono-ide">":2222"</code>) and restart the hub. Keys added here
                work once it is on.
              </p>
            }
          >
            <p class="m-0 mb-2 fs-11.5 text-[var(--sy-text-muted)]" data-testid="git-ssh-on">
              The hub serves its repos over SSH on port {s().port}. Host key{' '}
              <code class="font-mono-ide select-all">{s().fingerprint}</code>: check it the first
              time ssh asks.
            </p>
          </Show>
        )}
      </Show>
      <Show when={error()}>
        <p role="alert" class="m-0 mb-2 rounded-md bg-[var(--sy-red-soft)] px-3 py-2 text-[var(--sy-red)]">
          {error()}
        </p>
      </Show>
      <ul class="list-none m-0 p-0 divide-y divide-[var(--sy-hairline)]" aria-label="SSH keys">
        <For
          each={keys()}
          keyed={(k) => k.id}
          fallback={<li class="py-2 fs-11.5 text-[var(--sy-text-muted)]">No SSH keys yet.</li>}
        >
          {(k) => (
            <li class="flex items-center gap-3 py-2" data-ssh-key={k().fingerprint}>
              <span class="text-[var(--sy-text-muted)]">
                <Icon name="key" size={14} />
              </span>
              <div class="flex-1 min-w-0">
                <div class="truncate font-medium text-[var(--sy-text)]">{k().name}</div>
                <div class="fs-11 text-[var(--sy-text-muted)] truncate">
                  <span class="font-mono-ide">{k().fingerprint}</span> ·{' '}
                  {k().last_used_at ? `used ${ago(k().last_used_at ?? '')}` : 'never used'}
                </div>
              </div>
              <button
                type="button"
                class="sy-btn sy-btn-sm text-[var(--sy-red)]"
                aria-label={`Remove SSH key ${k().name}`}
                disabled={busy()}
                onClick={() => void remove(k())}
              >
                Remove
              </button>
            </li>
          )}
        </For>
      </ul>
      <form class="mt-2 flex flex-col gap-2" data-testid="add-ssh-key" onSubmit={(e) => void add(e)}>
        <label class="flex flex-col gap-1 fs-11 text-[var(--sy-text-muted)]">
          <span>
            Public key (one line, as <code class="font-mono-ide">{SSH_KEY_HINT}</code> prints it)
          </span>
          <textarea
            name="public_key"
            rows={2}
            spellcheck="false"
            class="sy-field sy-field-sm font-mono-ide fs-11"
            placeholder="ssh-ed25519 AAAA… me@laptop"
            value={draftKey()}
            onInput={(e) => setDraftKey(e.currentTarget.value)}
          />
        </label>
        <div class="flex gap-2">
          <input
            name="name"
            class="sy-field sy-field-sm flex-1 min-w-0"
            maxlength={100}
            aria-label="Key name"
            placeholder="Name (defaults to the key's comment)"
            value={draftName()}
            onInput={(e) => setDraftName(e.currentTarget.value)}
          />
          <button
            type="submit"
            class="sy-btn sy-btn-sm sy-btn-primary"
            disabled={busy() || !draftKey().trim()}
          >
            Add key
          </button>
        </div>
      </form>
    </section>
  );
}
