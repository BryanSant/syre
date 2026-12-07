import { For, Show, createMemo, createSignal, createUniqueId } from 'solid-js';
import { useApp } from '../../core/app-context';
import { repoBelongsToProject } from '../../core/models/syre.models';
import { Icon } from '../../shared/Icon';
import {
  ARGO_TOKEN_KEY,
  type GitOps,
  type GitOpsEdit,
  type GitOpsRule,
  type SecretSet,
  gitopsErrors,
  gitopsInput,
} from './deploy.models';

/** An edit in the form, with the row's own id (an edit has none). */
interface EditRow {
  id: number;
  edit: GitOpsEdit;
}

let nextRow = 1;

function row(e: Partial<GitOpsEdit> = {}): EditRow {
  return { id: nextRow++, edit: { ...e, rule: e.rule ?? 'kustomize', service: e.service ?? '' } };
}

export interface GitOpsEditorProps {
  projectId: string;
  initial?: GitOps;
  /** The environment's secret sets (Argo CD's token is in one). */
  secretSets?: readonly SecretSet[];
  submitLabel: string;
  busy?: boolean;
  onSave: (gitops: GitOps) => void;
  onCancel?: () => void;
}

/**
 * A gitops environment's manifests repo (docs/design/gitops.md): a repo of the project or a
 * git URL, the branch Argo CD or Flux follows, the directory, which image service's digest
 * goes into which file (kustomize images or a yaml key), and optionally the Argo CD
 * application to wait for (its token is the environment secret ARGOCD_AUTH_TOKEN).
 */
export function GitOpsEditor(props: GitOpsEditorProps) {
  const app = useApp();
  const uid = createUniqueId();
  // Seeded from the configuration the editor opened on (the caller passes a snapshot).
  const [source, setSource] = createSignal<'repo' | 'url'>(() => (props.initial?.url ? 'url' : 'repo'));
  const [repo, setRepo] = createSignal(() => props.initial?.repo ?? '');
  const [url, setUrl] = createSignal(() => props.initial?.url ?? '');
  const [branch, setBranch] = createSignal(() => props.initial?.branch ?? 'main');
  const [path, setPath] = createSignal(() => props.initial?.path ?? '');
  const [edits, setEdits] = createSignal<EditRow[]>(() =>
    props.initial?.edits.length ? props.initial.edits.map((e) => row(e)) : [row()],
  );
  const [argo, setArgo] = createSignal(() => !!props.initial?.argocd);
  const [argoUrl, setArgoUrl] = createSignal(() => props.initial?.argocd?.url ?? '');
  const [argoApp, setArgoApp] = createSignal(() => props.initial?.argocd?.application ?? '');
  const [argoSet, setArgoSet] = createSignal(() => props.initial?.argocd?.secret_set ?? '');
  const [argoMinutes, setArgoMinutes] = createSignal(() => {
    const ms = props.initial?.argocd?.timeout_ms;
    return ms ? String(Math.round(ms / 60_000)) : '';
  });
  const [touched, setTouched] = createSignal(false);

  const repos = createMemo(() => app.fleet.repos().filter((r) => repoBelongsToProject(r, props.projectId)));

  const value = createMemo<GitOps>(() => {
    const g: GitOps = {
      branch: branch(),
      path: path(),
      edits: edits().map((r) => r.edit),
    };
    if (source() === 'repo') g.repo = repo();
    else g.url = url();
    if (argo()) {
      const mins = Number(argoMinutes());
      g.argocd = {
        url: argoUrl(),
        application: argoApp(),
        secret_set: argoSet(),
        ...(Number.isFinite(mins) && mins > 0 ? { timeout_ms: Math.round(mins * 60_000) } : {}),
      };
    }
    return g;
  });
  const errors = createMemo(() => gitopsErrors(value()));
  const valid = createMemo(() => Object.keys(errors()).length === 0);

  function updateEdit(id: number, patch: Partial<GitOpsEdit>): void {
    setEdits((list) => list.map((r) => (r.id === id ? { id, edit: { ...r.edit, ...patch } } : r)));
  }

  function submit(ev: SubmitEvent): void {
    ev.preventDefault();
    setTouched(true);
    if (!valid()) return;
    props.onSave(gitopsInput(value()));
  }

  const err = (k: keyof ReturnType<typeof errors>) => (touched() ? errors()[k] : undefined);

  return (
    <form
      class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-3 space-y-2.5 fs-12"
      data-testid="gitops-editor"
      onSubmit={submit}
      novalidate
    >
      <fieldset class="m-0 p-0 border-0 space-y-1.5">
        <legend class="fs-11 font-semibold text-[var(--sy-text-muted)]">Manifests repo</legend>
        <div class="flex flex-wrap gap-3" role="radiogroup" aria-label="Where the manifests are">
          <label class="inline-flex items-center gap-1.5">
            <input type="radio" name={`${uid}-src`} checked={source() === 'repo'} onChange={() => setSource('repo')} />
            A repo of the project
          </label>
          <label class="inline-flex items-center gap-1.5">
            <input type="radio" name={`${uid}-src`} checked={source() === 'url'} onChange={() => setSource('url')} />
            A git URL
          </label>
        </div>
        <Show
          when={source() === 'repo'}
          fallback={
            <input
              class="sy-field sy-field-sm w-full max-w-md font-mono-ide"
              placeholder="https://github.com/acme/deploy.git"
              aria-label="Manifests repo URL"
              data-testid="gitops-url"
              value={url()}
              onInput={(e) => setUrl(e.currentTarget.value)}
            />
          }
        >
          <select
            class="sy-field sy-field-sm w-full max-w-md"
            aria-label="Manifests repo"
            data-testid="gitops-repo"
            value={repo()}
            onChange={(e) => setRepo(e.currentTarget.value)}
          >
            <option value="">Pick a repo…</option>
            <For each={repos()} keyed={(r) => r.id}>
              {(r) => (
                <option value={r().name} selected={r().name === repo()}>
                  {r().name}
                </option>
              )}
            </For>
          </select>
        </Show>
        <Show when={err('source')}>
          {(m) => (
            <p class="m-0 fs-11 text-[var(--sy-red)]" role="alert">
              {m()}
            </p>
          )}
        </Show>
        <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
          The hub commits there with the forge token it keeps for the URL&apos;s host (Settings → Forges), or
          directly when Syre hosts the repo.
        </p>
      </fieldset>

      <div class="flex flex-wrap gap-3">
        <label class="flex flex-col gap-1">
          <span class="fs-11 text-[var(--sy-text-muted)]">Branch</span>
          <input
            class="sy-field sy-field-sm w-40 font-mono-ide"
            data-testid="gitops-branch"
            value={branch()}
            onInput={(e) => setBranch(e.currentTarget.value)}
          />
        </label>
        <label class="flex flex-col gap-1">
          <span class="fs-11 text-[var(--sy-text-muted)]">Directory (optional)</span>
          <input
            class="sy-field sy-field-sm w-56 font-mono-ide"
            placeholder="apps/api/overlays/prod"
            data-testid="gitops-path"
            value={path()}
            onInput={(e) => setPath(e.currentTarget.value)}
          />
        </label>
      </div>
      <Show when={err('branch')}>
        {(m) => (
          <p class="m-0 fs-11 text-[var(--sy-red)]" role="alert">
            {m()}
          </p>
        )}
      </Show>

      <fieldset class="m-0 p-0 border-0 space-y-1.5">
        <legend class="fs-11 font-semibold text-[var(--sy-text-muted)]">Edits: where each image&apos;s digest is written</legend>
        <ul class="m-0 p-0 list-none space-y-1.5" data-testid="gitops-edits">
          <For each={edits()} keyed={(r) => r.id}>
            {(r, i) => {
              const e = () => r().edit;
              const set = (patch: Partial<GitOpsEdit>) => updateEdit(r().id, patch);
              return (
                <li class="flex flex-wrap items-center gap-1.5" data-testid="gitops-edit">
                  <select
                    class="sy-field sy-field-sm"
                    aria-label={`Rule of edit ${i() + 1}`}
                    data-testid="gitops-edit-rule"
                    value={e().rule}
                    onChange={(ev) => set({ rule: ev.currentTarget.value as GitOpsRule })}
                  >
                    <option value="kustomize">kustomize images</option>
                    <option value="yaml">yaml key</option>
                  </select>
                  <input
                    class="sy-field sy-field-sm w-28"
                    placeholder="service"
                    aria-label={`Image service of edit ${i() + 1}`}
                    data-testid="gitops-edit-service"
                    value={e().service}
                    onInput={(ev) => set({ service: ev.currentTarget.value })}
                  />
                  <input
                    class="sy-field sy-field-sm w-44 font-mono-ide"
                    placeholder={e().rule === 'kustomize' ? 'kustomization.yaml' : 'values.yaml'}
                    aria-label={`File of edit ${i() + 1}`}
                    data-testid="gitops-edit-file"
                    value={e().file ?? ''}
                    onInput={(ev) => set({ file: ev.currentTarget.value })}
                  />
                  <Show
                    when={e().rule === 'yaml'}
                    fallback={
                      <input
                        class="sy-field sy-field-sm w-40 font-mono-ide"
                        placeholder="images: name (optional)"
                        aria-label={`Image entry of edit ${i() + 1}`}
                        value={e().name ?? ''}
                        onInput={(ev) => set({ name: ev.currentTarget.value })}
                      />
                    }
                  >
                    <input
                      class="sy-field sy-field-sm w-40 font-mono-ide"
                      placeholder="image.tag"
                      aria-label={`Key path of edit ${i() + 1}`}
                      data-testid="gitops-edit-key"
                      value={e().key ?? ''}
                      onInput={(ev) => set({ key: ev.currentTarget.value })}
                    />
                  </Show>
                  <input
                    class="sy-field sy-field-sm w-56 font-mono-ide"
                    placeholder="repository (optional)"
                    aria-label={`Repository of edit ${i() + 1}`}
                    value={e().repository ?? ''}
                    onInput={(ev) => set({ repository: ev.currentTarget.value })}
                  />
                  <button
                    type="button"
                    class="sy-icon-btn sy-icon-btn-sm"
                    aria-label={`Remove edit ${i() + 1}`}
                    disabled={edits().length === 1}
                    onClick={() => setEdits((list) => list.filter((x) => x.id !== r().id))}
                  >
                    <Icon name="x" size={10} />
                  </button>
                </li>
              );
            }}
          </For>
        </ul>
        <button type="button" class="sy-btn sy-btn-sm" data-testid="gitops-add-edit" onClick={() => setEdits((l) => [...l, row()])}>
          <Icon name="plus" size={11} />
          Edit
        </button>
        <Show when={err('edits')}>
          {(m) => (
            <p class="m-0 fs-11 text-[var(--sy-red)]" role="alert">
              {m()}
            </p>
          )}
        </Show>
      </fieldset>

      <fieldset class="m-0 p-0 border-0 space-y-1.5">
        <label class="inline-flex items-center gap-2 text-[var(--sy-text)]">
          <input type="checkbox" data-testid="gitops-argo" checked={argo()} onChange={(e) => setArgo(e.currentTarget.checked)} />
          Wait for Argo CD to sync the commit and report it healthy
        </label>
        <Show when={argo()}>
          <div class="flex flex-wrap gap-1.5">
            <input
              class="sy-field sy-field-sm w-64 font-mono-ide"
              placeholder="https://argocd.example.com"
              aria-label="Argo CD URL"
              data-testid="gitops-argo-url"
              value={argoUrl()}
              onInput={(e) => setArgoUrl(e.currentTarget.value)}
            />
            <input
              class="sy-field sy-field-sm w-40"
              placeholder="application"
              aria-label="Argo CD application"
              data-testid="gitops-argo-app"
              value={argoApp()}
              onInput={(e) => setArgoApp(e.currentTarget.value)}
            />
            <input
              class="sy-field sy-field-sm w-32"
              placeholder="secret set"
              aria-label="Secret set with the Argo CD token"
              list={`${uid}-sets`}
              data-testid="gitops-argo-set"
              value={argoSet()}
              onInput={(e) => setArgoSet(e.currentTarget.value)}
            />
            <datalist id={`${uid}-sets`}>
              <For each={props.secretSets ?? []} keyed={(s) => s.id}>
                {(s) => <option value={s().name} />}
              </For>
            </datalist>
            <input
              type="number"
              min="1"
              max="120"
              class="sy-field sy-field-sm w-24"
              placeholder="10 min"
              aria-label="Minutes Argo CD has (default 10)"
              value={argoMinutes()}
              onInput={(e) => setArgoMinutes(e.currentTarget.value)}
            />
          </div>
          <p class="m-0 fs-11 text-[var(--sy-text-muted)]">
            The secret set needs the key <span class="font-mono-ide">{ARGO_TOKEN_KEY}</span> (an Argo CD API token).
            Without Argo CD, a deploy is done once its commit is pushed (Flux).
          </p>
          <Show when={err('argocd')}>
            {(m) => (
              <p class="m-0 fs-11 text-[var(--sy-red)]" role="alert">
                {m()}
              </p>
            )}
          </Show>
        </Show>
      </fieldset>

      <div class="flex justify-end gap-2">
        <Show when={props.onCancel}>
          <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.onCancel?.()}>
            Cancel
          </button>
        </Show>
        <button
          type="submit"
          class="sy-btn sy-btn-sm sy-btn-primary"
          data-testid="gitops-save"
          disabled={!!props.busy || (touched() && !valid())}
        >
          {props.submitLabel}
        </button>
      </div>
    </form>
  );
}
