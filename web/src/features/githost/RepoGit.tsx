import { For, Show, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { Repo } from '../../core/models/syre.models';
import { mirrorSummary } from './githost';
import { errorText } from '../../shared/error-text';

export interface RepoGitProps {
  repo: Repo;
  class?: string;
}

/**
 * A hosted repo's git line in Projects and repos: its SSH URL when the hub serves SSH, and
 * its mirror on a machine (which one, how far behind the hub it is).
 */
export function RepoGit(props: RepoGitProps) {
  const app = useApp();
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');

  const setMirror = async (machine: string) => {
    const r = props.repo;
    setBusy(true);
    setError('');
    try {
      const mirror = await app.githostApi.setMirror(r.id, machine);
      app.fleet.upsertRepo({ ...r, mirror: mirror ?? undefined });
    } catch (err) {
      setError(errorText(err, String(err)));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div class={props.class}>
      <Show when={props.repo.ssh_url}>
        {(url) => (
          <p class="m-0 fs-11 text-[var(--sy-text-muted)]" data-testid={`repo-ssh-url-${props.repo.sid}`}>
            Over SSH: <span class="font-mono-ide select-all">git clone {url()}</span> (add your key
            under Settings → Devices)
          </p>
        )}
      </Show>
      <div class="mt-0.5 flex flex-wrap items-center gap-2 fs-11 text-[var(--sy-text-muted)]">
        <label class="flex items-center gap-1">
          Mirror on
          <select
            class="sy-field sy-field-sm fs-11 py-0.5"
            aria-label={`Mirror of repo ${props.repo.name}`}
            data-testid={`repo-mirror-${props.repo.sid}`}
            disabled={busy()}
            value={props.repo.mirror?.machine_id ?? ''}
            onChange={(e) => void setMirror(e.currentTarget.value)}
          >
            <option value="">No mirror</option>
            <For each={app.fleet.workers()} keyed={(w) => w.id}>
              {(w) => <option value={w().id}>{w().name}</option>}
            </For>
          </select>
        </label>
        <Show when={props.repo.mirror}>
          {(m) => (
            <span
              style={{ color: m().state === 'failed' ? 'var(--sy-red)' : undefined }}
              data-testid={`repo-mirror-state-${props.repo.sid}`}
              title={m().path ?? ''}
            >
              {mirrorSummary(m())}
            </span>
          )}
        </Show>
        <Show when={error()}>
          <span role="alert" class="text-[var(--sy-red)]">
            {error()}
          </span>
        </Show>
      </div>
    </div>
  );
}
