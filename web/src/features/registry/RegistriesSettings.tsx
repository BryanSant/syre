import { For, Show, createMemo, createSignal, createUniqueId, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import { ApiError } from '../../core/services/api-client.service';
import { ToneChip } from '../../shared/ToneChip';
import { absoluteTime, ago } from '../ship/ship.models';
import {
  type CredentialForm,
  type ExternalRegistry,
  REGISTRY_KINDS,
  type RegistryKind,
  credentialFormOf,
  credentialInputOf,
  emptyCredentialForm,
  kindOfHost,
  registryKindLabel,
  validateCredential,
} from './registry.models';

function message(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

/** A registry's credential form: the kind's fields; secrets write-only (a stored one is kept when left empty). */
function CredentialEditor(props: { existing?: ExternalRegistry; onSaved: (r: ExternalRegistry) => void; onCancel: () => void }) {
  const app = useApp();
  const uid = createUniqueId();
  const [form, setForm] = createSignal<CredentialForm>(() => (props.existing ? credentialFormOf(props.existing) : emptyCredentialForm()));
  const [touched, setTouched] = createSignal(false);
  const [busy, setBusy] = createSignal(false);
  const [error, setError] = createSignal('');
  const errors = createMemo(() => validateCredential(form(), props.existing));
  const shown = (k: keyof CredentialForm) => (touched() ? errors()[k] : undefined);
  const stored = () => !!props.existing?.has_secret;

  function set<K extends keyof CredentialForm>(k: K, v: CredentialForm[K]): void {
    setForm((f) => ({ ...f, [k]: v }));
  }

  function setHost(host: string): void {
    const kind = kindOfHost(host);
    setForm((f) => ({ ...f, host, kind: kind ?? f.kind }));
  }

  async function readKeyFile(file: File | undefined): Promise<void> {
    if (!file) return;
    set('serviceAccountJson', await file.text());
  }

  async function save(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    setTouched(true);
    if (Object.keys(errors()).length) return;
    setBusy(true);
    setError('');
    try {
      const r = await app.registryApi.setCredential(form().host.trim(), credentialInputOf(form()));
      props.onSaved(r);
    } catch (err) {
      setError(message(err));
    } finally {
      setBusy(false);
    }
  }

  const field = (k: keyof CredentialForm, label: string, opts: { secret?: boolean; placeholder?: string; mono?: boolean } = {}) => (
    <label class="flex flex-col gap-1 min-w-0">
      <span class="fs-11.5 text-[var(--sy-text-secondary)]">{label}</span>
      <input
        type={opts.secret ? 'password' : 'text'}
        autocomplete="off"
        class={['sy-field sy-field-sm w-full', { 'font-mono-ide': opts.mono }]}
        placeholder={opts.secret && stored() ? 'stored: leave empty to keep' : (opts.placeholder ?? '')}
        data-testid={`registry-${k}`}
        aria-invalid={shown(k) ? 'true' : undefined}
        value={String(form()[k])}
        onInput={(e) => set(k, e.currentTarget.value as never)}
      />
      <Show when={shown(k)}>
        {(m) => (
          <span class="fs-11 text-[var(--sy-red)]" role="alert">
            {m()}
          </span>
        )}
      </Show>
    </label>
  );

  return (
    <form class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] p-3 flex flex-col gap-2.5" data-testid="registry-editor" onSubmit={(e) => void save(e)} novalidate>
      <div class="grid gap-2 sm:grid-cols-2">
        <label class="flex flex-col gap-1">
          <span class="fs-11.5 text-[var(--sy-text-secondary)]">Host</span>
          <input
            class="sy-field sy-field-sm font-mono-ide"
            placeholder="ghcr.io"
            data-testid="registry-host"
            disabled={!!props.existing}
            value={form().host}
            onInput={(e) => setHost(e.currentTarget.value)}
          />
          <Show when={shown('host')}>
            {(m) => (
              <span class="fs-11 text-[var(--sy-red)]" role="alert">
                {m()}
              </span>
            )}
          </Show>
        </label>
        <label class="flex flex-col gap-1">
          <span class="fs-11.5 text-[var(--sy-text-secondary)]">Kind</span>
          <select class="sy-field sy-field-sm" data-testid="registry-kind" value={form().kind} onChange={(e) => set('kind', e.currentTarget.value as RegistryKind)}>
            <For each={REGISTRY_KINDS} keyed={(k) => k}>
              {(k) => <option value={k()}>{registryKindLabel(k())}</option>}
            </For>
          </select>
        </label>
        <Show when={form().kind === 'ghcr'}>
          {field('username', 'User name (optional)')}
          {field('token', 'Token (optional)', { secret: true })}
          <p class="m-0 sm:col-span-2 fs-11 text-[var(--sy-text-muted)]">Left empty, the hub uses the GitHub token in Settings → Forges.</p>
        </Show>
        <Show when={form().kind === 'dockerhub'}>
          {field('username', 'User name')}
          {field('token', 'Access token', { secret: true })}
        </Show>
        <Show when={form().kind === 'ecr' || form().kind === 'gar'}>
          <label class="sm:col-span-2 inline-flex items-center gap-2 fs-12 text-[var(--sy-text)]">
            <input type="checkbox" data-testid="registry-from-env" checked={form().fromEnvironment} onChange={(e) => set('fromEnvironment', e.currentTarget.checked)} />
            Read it from the hub&apos;s environment ({form().kind === 'ecr' ? 'AWS_ACCESS_KEY_ID…' : 'GOOGLE_APPLICATION_CREDENTIALS'})
          </label>
        </Show>
        <Show when={form().kind === 'ecr'}>
          {field('region', 'Region', { placeholder: 'from the host', mono: true })}
          <Show when={!form().fromEnvironment}>
            {field('accessKeyId', 'Access key id', { mono: true })}
            {field('secretAccessKey', 'Secret access key', { secret: true })}
            {field('sessionToken', 'Session token (optional)', { secret: true })}
          </Show>
        </Show>
        <Show when={form().kind === 'gar' && !form().fromEnvironment}>
          <label class="sm:col-span-2 flex flex-col gap-1">
            <span class="fs-11.5 text-[var(--sy-text-secondary)]">Service account key (JSON)</span>
            <input
              type="file"
              accept="application/json,.json"
              class="fs-11.5"
              data-testid="registry-key-file"
              aria-describedby={`${uid}-gar`}
              onChange={(e) => void readKeyFile(e.currentTarget.files?.[0])}
            />
            <span id={`${uid}-gar`} class="fs-11 text-[var(--sy-text-muted)]">
              {form().serviceAccountJson ? 'A key file is read; it is sent once and sealed.' : stored() ? 'A key is stored: pick a file to replace it.' : 'Pick the key file.'}
            </span>
            <Show when={shown('serviceAccountJson')}>
              {(m) => (
                <span class="fs-11 text-[var(--sy-red)]" role="alert">
                  {m()}
                </span>
              )}
            </Show>
          </label>
        </Show>
      </div>
      <Show when={error()}>
        {(e) => (
          <p class="m-0 fs-11.5 text-[var(--sy-red)] break-words" role="alert" data-testid="registry-error">
            {e()}
          </p>
        )}
      </Show>
      <div class="flex justify-end gap-2">
        <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.onCancel()}>
          Cancel
        </button>
        <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="registry-save" disabled={busy()}>
          Save credential
        </button>
      </div>
    </form>
  );
}

/**
 * Settings → Registries (docs/design/registry.md, "External registries"): the registries the
 * hub pushes images to and that targets pull external images from, each with its
 * credential's kind and public parts. Secrets are write-only: "stored" says one is kept.
 * Check signs in now; the hub's refusal says why.
 */
export function RegistriesSettings() {
  const app = useApp();
  const [list, setList] = createSignal<ExternalRegistry[]>([]);
  const [error, setError] = createSignal('');
  const [editing, setEditing] = createSignal<ExternalRegistry | 'new' | null>(null);
  const [checks, setChecks] = createSignal<Record<string, string>>({});
  const [busy, setBusy] = createSignal<Record<string, boolean>>({});

  async function load(): Promise<void> {
    try {
      setList((await app.registryApi.registries()).registries);
      setError('');
    } catch (err) {
      setError(message(err));
    }
  }

  onSettled(() => {
    void load();
  });

  const put = (r: ExternalRegistry) => setList((l) => [...l.filter((x) => x.host !== r.host), r].sort((a, b) => a.host.localeCompare(b.host)));

  async function check(r: ExternalRegistry): Promise<void> {
    setBusy((b) => ({ ...b, [r.host]: true }));
    try {
      put(await app.registryApi.check(r.host));
      setChecks((c) => ({ ...c, [r.host]: 'ok' }));
    } catch (err) {
      const got = err instanceof ApiError ? (err.details['registry'] as ExternalRegistry | undefined) : undefined;
      if (got?.host) put(got);
      setChecks((c) => ({ ...c, [r.host]: message(err) }));
    } finally {
      setBusy((b) => ({ ...b, [r.host]: false }));
    }
  }

  async function remove(r: ExternalRegistry): Promise<void> {
    const ok = await app.confirmDialog.confirm({
      title: 'Forget this credential?',
      message: `Forget the credential for ${r.host}? Pushes there and pulls of its images will fail until you set one again.`,
      confirmLabel: 'Forget credential',
      danger: true,
    });
    if (!ok) return;
    try {
      await app.registryApi.deleteCredential(r.host);
      setList((l) => l.filter((x) => x.host !== r.host));
    } catch (err) {
      setError(message(err));
    }
  }

  return (
    <section
      id="settings-registries"
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="settings-registries"
      aria-labelledby="sy-registries-title"
    >
      <div id="sy-registries-title" class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]">
        Registries
      </div>
      <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
        Outside registries the hub pushes a project&apos;s images to (Projects → Images → Publish to), and signs deploy
        targets in to when a release pins an image there. Credentials are sealed with the hub&apos;s key and never leave
        it: a target gets a short-lived pull token.
      </p>
      <Show when={error()}>
        {(e) => (
          <p class="m-0 text-[var(--sy-red)]" role="alert">
            {e()}
          </p>
        )}
      </Show>
      <ul class="m-0 p-0 list-none flex flex-col gap-2" data-testid="registries-list">
        <For each={list()} keyed={(r) => r.host} fallback={<li class="text-[var(--sy-text-muted)]">No outside registry yet.</li>}>
          {(r) => (
            <li class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-3 flex flex-col gap-1.5" data-testid="registry" data-host={r().host}>
              <Show
                when={editing() !== 'new' && (editing() as ExternalRegistry | null)?.host === r().host}
                fallback={
                  <>
                    <div class="flex flex-wrap items-center gap-2">
                      <span class="font-mono-ide fs-12.5 font-semibold text-[var(--sy-text)]">{r().host}</span>
                      <span class="text-[var(--sy-text-secondary)]">{registryKindLabel(r().kind)}</span>
                      <Show
                        when={r().has_secret || r().from_environment}
                        fallback={
                          <ToneChip tone={r().kind === 'ghcr' ? 'muted' : 'waiting'} testId="registry-secret">
                            {r().kind === 'ghcr' ? 'uses the GitHub forge token' : 'no secret'}
                          </ToneChip>
                        }
                      >
                        <ToneChip tone="ok" testId="registry-secret">
                          {r().from_environment ? 'from the hub’s environment' : 'stored'}
                        </ToneChip>
                      </Show>
                    </div>
                    <div class="flex flex-wrap gap-x-3 fs-11.5 text-[var(--sy-text-muted)]">
                      <Show when={r().username}>{(u) => <span>user {u()}</span>}</Show>
                      <Show when={r().access_key_id}>{(k) => <span class="font-mono-ide">key {k()}</span>}</Show>
                      <Show when={r().region}>{(g) => <span>{g()}</span>}</Show>
                      <Show when={r().client_email}>{(c) => <span>{c()}</span>}</Show>
                      <Show when={r().last_used_at}>
                        {(t) => (
                          <span>
                            used{' '}
                            <time datetime={t()} title={absoluteTime(t())}>
                              {ago(t())}
                            </time>
                          </span>
                        )}
                      </Show>
                    </div>
                    <Show when={checks()[r().host] && checks()[r().host] !== 'ok' ? checks()[r().host] : r().last_error}>
                      {(e) => (
                        <p class="m-0 fs-11.5 text-[var(--sy-red)] break-words" role="alert" data-testid="registry-last-error">
                          {e()}
                        </p>
                      )}
                    </Show>
                    <Show when={checks()[r().host] === 'ok'}>
                      <p class="m-0 fs-11.5 text-[var(--sy-green)]" role="status" data-testid="registry-check-ok">
                        Signed in.
                      </p>
                    </Show>
                    <div class="flex flex-wrap gap-1.5">
                      <button type="button" class="sy-btn sy-btn-sm" data-testid="registry-check" disabled={!!busy()[r().host]} onClick={() => void check(r())}>
                        Check
                      </button>
                      <button type="button" class="sy-btn sy-btn-sm" onClick={() => setEditing(r())}>
                        Replace credential
                      </button>
                      <span class="flex-1" />
                      <button type="button" class="sy-btn sy-btn-sm text-[var(--sy-red)]" onClick={() => void remove(r())}>
                        Forget
                      </button>
                    </div>
                  </>
                }
              >
                <CredentialEditor existing={editing() as ExternalRegistry} onSaved={(x) => { put(x); setEditing(null); }} onCancel={() => setEditing(null)} />
              </Show>
            </li>
          )}
        </For>
      </ul>
      <Show
        when={editing() === 'new'}
        fallback={
          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="registry-new" onClick={() => setEditing('new')}>
            Add a registry
          </button>
        }
      >
        <CredentialEditor onSaved={(x) => { put(x); setEditing(null); }} onCancel={() => setEditing(null)} />
      </Show>
    </section>
  );
}

export default RegistriesSettings;
