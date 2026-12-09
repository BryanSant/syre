import { For, Show, createMemo, createSignal, createUniqueId, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { ToneChip } from '../../shared/ToneChip';
import { pushStateTone } from './registry.models';
import { absoluteTime, timeAgo } from '../../shared/duration';
import { shortDigest } from '../../shared/digest';

/**
 * Projects and repos → Images → Publish to (docs/design/registry.md, "External registries"):
 * where the project's pipeline images go after every passed run on the default branch
 * (tagged with the commit), each target's recent pushes with their state, and Retry for a
 * failed one. The hub pushes from its own store with the registry's credential (Settings →
 * Registries); an agent cannot redirect an image.
 */
export function PushTargets(props: { projectId: string; images: readonly string[] }) {
  const app = useApp();
  const uid = createUniqueId();
  const [image, setImage] = createSignal('');
  const [repository, setRepository] = createSignal('');
  const targets = createMemo(() => app.registryPushes.targets(props.projectId));
  const valid = createMemo(() => !!image().trim() && /^[a-z0-9.-]+(:\d+)?\/[a-z0-9._/-]+$/i.test(repository().trim()));

  onSettled(() => {
    void app.registryPushes.load(props.projectId);
  });

  async function add(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    if (!valid()) return;
    if (await app.registryPushes.add(props.projectId, image().trim(), repository().trim())) {
      setImage('');
      setRepository('');
    }
  }

  return (
    <section class="mt-4 flex flex-col gap-2 fs-12" aria-labelledby={`${uid}-title`} data-testid="push-targets">
      <h3 id={`${uid}-title`} class="m-0 fs-13 font-semibold text-[var(--sy-text)]">
        Publish to
      </h3>
      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
        After every passed run on the default branch, the hub pushes the image to these repositories, tagged with the
        commit. The registry&apos;s credential is in Settings → Registries.
      </p>
      <ul class="m-0 p-0 list-none flex flex-col gap-2">
        <For each={targets()} keyed={(t) => t.id} fallback={<li class="text-[var(--sy-text-muted)]">Not published anywhere else.</li>}>
          {(t) => (
            <li class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-2.5 flex flex-col gap-1.5" data-testid="push-target" data-repository={t().repository}>
              <div class="flex flex-wrap items-center gap-2">
                <span class="font-semibold text-[var(--sy-text)]">{t().image}</span>
                <span class="text-[var(--sy-text-muted)]">→</span>
                <span class="font-mono-ide break-all">{t().repository}</span>
                <span class="flex-1" />
                <button
                  type="button"
                  class="sy-icon-btn sy-icon-btn-sm"
                  aria-label={`Stop publishing ${t().image} to ${t().repository}`}
                  disabled={app.registryPushes.busy.has(t().id)}
                  onClick={() => void app.registryPushes.remove(t())}
                >
                  <Icon name="trash" size={12} />
                </button>
              </div>
              <ul class="m-0 p-0 list-none flex flex-col gap-1" aria-label={`Pushes to ${t().repository}`}>
                <For each={app.registryPushes.pushes(t().id)} keyed={(p) => p.id} fallback={<li class="fs-11.5 text-[var(--sy-text-muted)]">No push yet.</li>}>
                  {(p) => (
                    <li class="flex flex-wrap items-center gap-2 fs-11.5 min-w-0" data-testid="image-push" data-state={p().state}>
                      <ToneChip tone={pushStateTone(p().state)} testId="image-push-state">
                        {p().state}
                      </ToneChip>
                      <span class="font-mono-ide break-all text-[var(--sy-text-secondary)]">{p().destination}</span>
                      <span class="font-mono-ide text-[var(--sy-text-muted)]" title={p().digest}>
                        {shortDigest(p().digest)}
                      </span>
                      <Show when={p().run_sid}>{(s) => <span class="text-[var(--sy-text-muted)]">run {displayId(s())}</span>}</Show>
                      <time class="text-[var(--sy-text-muted)]" datetime={p().updated_at} title={absoluteTime(p().updated_at)}>
                        {timeAgo(p().updated_at)}
                      </time>
                      <Show when={p().state === 'failed'}>
                        <button
                          type="button"
                          class="sy-btn sy-btn-sm"
                          data-testid="image-push-retry"
                          disabled={app.registryPushes.busy.has(p().id)}
                          onClick={() => void app.registryPushes.retry(p())}
                        >
                          Retry
                        </button>
                      </Show>
                      <Show when={p().error}>
                        {(e) => (
                          <span class="basis-full text-[var(--sy-red)] break-words">
                            {p().attempts > 1 ? `${p().attempts} tries: ` : ''}
                            {e()}
                          </span>
                        )}
                      </Show>
                    </li>
                  )}
                </For>
              </ul>
            </li>
          )}
        </For>
      </ul>
      <form class="flex flex-wrap items-center gap-1.5" data-testid="push-target-form" onSubmit={(e) => void add(e)}>
        <input
          class="sy-field sy-field-sm w-32"
          placeholder="image"
          aria-label="Pipeline image ([[image]] name)"
          list={`${uid}-images`}
          data-testid="push-target-image"
          value={image()}
          onInput={(e) => setImage(e.currentTarget.value)}
        />
        <datalist id={`${uid}-images`}>
          <For each={props.images} keyed={(n) => n}>
            {(n) => <option value={n()} />}
          </For>
        </datalist>
        <input
          class="sy-field sy-field-sm w-72 font-mono-ide"
          placeholder="ghcr.io/acme/api"
          aria-label="Repository (host and path, no tag)"
          data-testid="push-target-repository"
          value={repository()}
          onInput={(e) => setRepository(e.currentTarget.value)}
        />
        <button type="submit" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="push-target-add" disabled={!valid() || app.registryPushes.busy.has('add')}>
          Publish there
        </button>
      </form>
      <Show when={app.registryPushes.error()}>
        {(e) => (
          <p class="m-0 fs-11.5 text-[var(--sy-red)]" role="alert">
            {e()}
          </p>
        )}
      </Show>
    </section>
  );
}
