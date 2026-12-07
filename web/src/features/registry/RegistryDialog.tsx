import { For, Show, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { Project } from '../../core/models/syre.models';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { formatBytes } from '../../shared/machines/machine-specs';
import { Contained } from '../../shared/Contained';
import { PushTargets } from './PushTargets';
import {
  type RegistryProject,
  type RegistryRepository,
  type RegistryTag,
  pullCommand,
  registryHost,
  shortDigest,
} from './registry.models';

export interface RegistryDialogProps {
  project: Project;
  onClose: () => void;
}

/**
 * A project's images in the hub's OCI registry (docs/design/registry.md): each repository
 * with its tags, the digest and size each names, the command that pulls it, and a way to
 * delete a tag. Pushing is done by builds and container tools (`docker login <hub>` with a
 * Syre token as the password).
 */
export function RegistryDialog(props: RegistryDialogProps) {
  const app = useApp();
  const host = registryHost();
  const [view, setView] = createSignal<RegistryProject | null>(null);
  const [error, setError] = createSignal('');
  const [busy, setBusy] = createSignal(false);

  const message = (err: unknown) => (err instanceof Error ? err.message : String(err));

  const load = async (projectId: string) => {
    try {
      setView(await app.registryApi.project(projectId));
      setError('');
    } catch (err) {
      setError(message(err));
    }
  };

  onSettled(() => {
    void load(props.project.id);
  });

  const deleteTag = async (r: RegistryRepository, t: RegistryTag) => {
    const projectId = props.project.id;
    const ok = await app.confirmDialog.confirm({
      title: 'Delete tag?',
      message: `Delete ${r.name}:${t.name}? The image goes once no other tag or index names it.`,
      confirmLabel: 'Delete tag',
      danger: true,
    });
    if (!ok) return;
    setBusy(true);
    try {
      await app.registryApi.deleteTag(r.id, t.name);
      await load(projectId);
    } catch (err) {
      setError(message(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <ModalDialog
      open={true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="sy-registry-title"
      panelClass="w-full max-w-3xl rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-5 max-h-[86vh] overflow-y-auto"
    >
      <div data-dialog-header="" class="flex items-start gap-3 mb-3">
        <div class="flex-1 min-w-0">
          <h2 id="sy-registry-title" class="m-0 fs-15 font-semibold">
            Registry
          </h2>
          <p class="m-0 mt-1 fs-12 text-[var(--sy-text-secondary)] truncate">
            {props.project.name}: images named{' '}
            <span class="font-mono-ide">
              {host}/{view()?.key ?? '…'}/&lt;name&gt;
            </span>
          </p>
        </div>
        <button type="button" class="sy-icon-btn" aria-label="Close" onClick={() => props.onClose()}>
          <Icon name="close" size={15} />
        </button>
      </div>

      <Show when={error()}>
        <p
          role="alert"
          class="m-0 mb-3 rounded-[var(--sy-radius-md)] bg-[var(--sy-red-soft)] px-3 py-2 fs-12 text-[var(--sy-red)]"
        >
          {error()}
        </p>
      </Show>

      <Show
        when={view()}
        fallback={
          <Show when={!error()}>
            <p class="m-0 fs-12.5 text-[var(--sy-text-muted)]">Loading…</p>
          </Show>
        }
      >
        {(v) => (
          <>
            <Show
              when={v().repositories.length > 0}
              fallback={
                <div class="fs-12.5 text-[var(--sy-text-muted)]" data-testid="registry-empty">
                  <p class="m-0">
                    No images yet. Sign a container tool in with a Syre token as the password, then
                    push:
                  </p>
                  <p class="m-0 mt-1 font-mono-ide select-all">docker login {host}</p>
                  <p class="m-0 mt-1 font-mono-ide select-all">
                    docker push {host}/{v().key}/api:v1
                  </p>
                </div>
              }
            >
              <ul class="m-0 p-0 list-none flex flex-col gap-2" data-testid="registry-repositories">
                <For each={v().repositories} keyed={(r) => r.id}>
                  {(r) => (
                    <li
                      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-1)] p-3"
                      data-testid={`registry-repo-${r().name}`}
                    >
                      <h3 class="m-0 fs-13 font-semibold font-mono-ide truncate">{r().name}</h3>
                      <Show when={r().tags.length === 0}>
                        <p class="m-0 mt-1 fs-11.5 text-[var(--sy-text-muted)]">
                          No tags (untagged images go a day after they were pushed).
                        </p>
                      </Show>
                      <ul class="m-0 mt-1.5 p-0 list-none flex flex-col gap-1">
                        <For each={r().tags} keyed={(t) => t.name}>
                          {(t) => (
                            <li
                              class="flex flex-wrap items-center gap-2 fs-11.5"
                              data-testid={`registry-tag-${r().name}:${t().name}`}
                            >
                              <span class="font-mono-ide font-semibold">{t().name}</span>
                              <span class="font-mono-ide text-[var(--sy-text-muted)]" title={t().digest}>
                                {shortDigest(t().digest)}
                              </span>
                              <span class="text-[var(--sy-text-muted)]">{formatBytes(t().size)}</span>
                              <span
                                class="flex-1 min-w-0 font-mono-ide text-[var(--sy-text-secondary)] select-all truncate"
                                title={pullCommand(host, r(), t())}
                              >
                                {pullCommand(host, r(), t())}
                              </span>
                              <button
                                type="button"
                                class="sy-icon-btn sy-icon-btn-sm"
                                disabled={busy()}
                                aria-label={`Delete tag ${r().name}:${t().name}`}
                                data-testid={`registry-delete-${r().name}:${t().name}`}
                                onClick={() => void deleteTag(r(), t())}
                              >
                                <Icon name="trash" size={12} />
                              </button>
                            </li>
                          )}
                        </For>
                      </ul>
                    </li>
                  )}
                </For>
              </ul>
            </Show>
            <p class="m-0 mt-3 fs-11 text-[var(--sy-text-muted)]">
              Docker and podman need HTTPS for a registry that is not on this machine: pull from
              elsewhere once the hub has HTTPS (Tailscale Serve, a reverse proxy), or tell them the
              hub is an insecure registry. Machines of the fleet need neither: syred speaks to the
              hub itself.
            </p>
            <Contained name="Publish to">
              <PushTargets projectId={props.project.id} images={v().repositories.map((r) => r.path)} />
            </Contained>
          </>
        )}
      </Show>
    </ModalDialog>
  );
}
