import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { ForgeHost } from '../../core/models/forge.models';
import type { Project } from '../../core/models/syre.models';
import { ApiError, type ApiClientService } from '../../core/services/api-client.service';
import { credentialSourceLabel, hasStoredToken } from '../../layout/ForgeSettings';
import { Contained } from '../../shared/Contained';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { ToneChip } from '../../shared/ToneChip';
import { absoluteTime, ago } from '../ship/ship.models';
import {
  TRACKER_KINDS,
  type Tracker,
  type TrackerKind,
  configFields,
  configInput,
  parseConfig,
  tokenHost,
  trackerKindLabel,
  trackerSummary,
  validateConfig,
} from './tracker.models';

/** The tracker REST routes (internal/controller/tracker_api.go; a person's session only). */
export class TrackerApiService {
  constructor(private readonly api: ApiClientService) {}

  list(projectId: string): Promise<{ trackers: Tracker[] | null }> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/trackers`);
  }

  create(projectId: string, kind: TrackerKind, config: Record<string, string>): Promise<Tracker> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/trackers`, {
      method: 'POST',
      body: JSON.stringify({ kind, config }),
    });
  }

  update(id: string, change: { enabled?: boolean; config?: Record<string, string> }): Promise<Tracker> {
    return this.api.request(`/api/trackers/${encodeURIComponent(id)}`, { method: 'PATCH', body: JSON.stringify(change) });
  }

  delete(id: string): Promise<{ ok: boolean }> {
    return this.api.request(`/api/trackers/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  /** One pull-then-push cycle now; a 502's details carry the tracker. */
  sync(id: string): Promise<Tracker> {
    return this.api.request(`/api/trackers/${encodeURIComponent(id)}/sync`, { method: 'POST', body: '{}' });
  }
}

function message(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

/** A kind's config fields, typed per kind. */
function ConfigEditor(props: {
  kind: TrackerKind;
  initial: Record<string, string>;
  submitLabel: string;
  busy: boolean;
  onSave: (cfg: Record<string, string>) => void;
  onCancel: () => void;
}) {
  const [cfg, setCfg] = createSignal<Record<string, string>>(() => ({ ...props.initial }));
  const [touched, setTouched] = createSignal(false);
  const errors = createMemo(() => validateConfig(props.kind, cfg()));
  return (
    <form
      class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-3 flex flex-col gap-2 fs-12"
      data-testid="tracker-editor"
      novalidate
      onSubmit={(e) => {
        e.preventDefault();
        setTouched(true);
        if (Object.keys(errors()).length === 0) props.onSave(configInput(props.kind, cfg()));
      }}
    >
      <div class="grid gap-2 sm:grid-cols-2">
        <For each={configFields(props.kind)} keyed={(f) => f.key}>
          {(f) => (
            <label class="flex flex-col gap-1 min-w-0">
              <span class="fs-11.5 text-[var(--sy-text-secondary)]">
                {f().label}
                {f().required ? '' : ' (optional)'}
              </span>
              <input
                class="sy-field sy-field-sm font-mono-ide"
                placeholder={f().placeholder}
                data-testid={`tracker-${f().key}`}
                aria-invalid={touched() && errors()[f().key] ? 'true' : undefined}
                value={cfg()[f().key] ?? ''}
                onInput={(e) => {
                  const v = e.currentTarget.value;
                  setCfg((c) => ({ ...c, [f().key]: v }));
                }}
              />
              <Show when={touched() && errors()[f().key]} fallback={<Show when={f().hint}>{(h) => <span class="fs-11 text-[var(--sy-text-muted)]">{h()}</span>}</Show>}>
                {(m) => (
                  <span class="fs-11 text-[var(--sy-red)]" role="alert">
                    {m()}
                  </span>
                )}
              </Show>
            </label>
          )}
        </For>
      </div>
      <div class="flex justify-end gap-2">
        <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.onCancel()}>
          Cancel
        </button>
        <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="tracker-save" disabled={props.busy}>
          {props.submitLabel}
        </button>
      </div>
    </form>
  );
}

/** The token a tracker reads: the host's stored credential, and a way to paste one (never shown back). */
function TokenRow(props: { host: string; forge?: ForgeHost; onSaved: () => void }) {
  const app = useApp();
  const [open, setOpen] = createSignal(false);
  const [token, setToken] = createSignal('');
  const [error, setError] = createSignal('');
  const source = createMemo(() => props.forge?.credential_source ?? 'none');

  async function save(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    if (!token()) return;
    setError('');
    try {
      await app.api.putForgeToken(props.host, token());
      setToken('');
      setOpen(false);
      props.onSaved();
    } catch (err) {
      setError(message(err));
    }
  }

  return (
    <div class="flex flex-col gap-1 fs-11.5" data-testid="tracker-token" data-host={props.host}>
      <div class="flex flex-wrap items-center gap-2">
        <span class="text-[var(--sy-text-muted)]">Token for</span>
        <span class="font-mono-ide text-[var(--sy-text)]">{props.host}</span>
        <ToneChip tone={source() === 'none' ? 'waiting' : 'ok'} testId="tracker-token-source">
          {credentialSourceLabel(source(), props.forge?.kind ?? '')}
        </ToneChip>
        <button type="button" class="sy-btn sy-btn-sm" data-testid="tracker-token-paste" onClick={() => setOpen((o) => !o)}>
          {hasStoredToken(source()) ? 'Replace token' : 'Paste token'}
        </button>
      </div>
      <Show when={open()}>
        <form class="flex flex-wrap items-center gap-1.5" onSubmit={(e) => void save(e)}>
          <input
            type="password"
            autocomplete="off"
            class="sy-field sy-field-sm w-72"
            aria-label={`Token for ${props.host}`}
            data-testid="tracker-token-input"
            value={token()}
            onInput={(e) => setToken(e.currentTarget.value)}
          />
          <button type="submit" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="tracker-token-save" disabled={!token()}>
            Save token
          </button>
          <span class="fs-11 text-[var(--sy-text-muted)]">Sealed on the hub; never shown again.</span>
        </form>
      </Show>
      <Show when={error()}>
        {(e) => (
          <span class="text-[var(--sy-red)]" role="alert">
            {e()}
          </span>
        )}
      </Show>
    </div>
  );
}

export interface TrackersDialogProps {
  project: Project;
  onClose: () => void;
}

/**
 * Projects and repos → a project's trackers (docs/design/trackers.md): GitHub Issues, Linear,
 * Jira or a ka store, each with its typed settings, its last pull and push and its last error
 * (a rate limit says until when), Sync now, and the token the hub keeps for its host.
 */
export function TrackersDialog(props: TrackersDialogProps) {
  const app = useApp();
  const trackerApi = new TrackerApiService(app.api);
  const [trackers, setTrackers] = createSignal<Tracker[]>([]);
  const [forges, setForges] = createSignal<ForgeHost[]>([]);
  const [error, setError] = createSignal('');
  const [busy, setBusy] = createSignal(false);
  const [adding, setAdding] = createSignal<TrackerKind | null>(null);
  const [editing, setEditing] = createSignal<string | null>(null);
  const [syncErrors, setSyncErrors] = createSignal<Record<string, string>>({});
  const now = () => Date.now();

  async function load(): Promise<void> {
    try {
      const [t, f] = await Promise.all([trackerApi.list(props.project.id), app.api.listForges().catch(() => ({ forges: [] }))]);
      setTrackers(t.trackers ?? []);
      setForges(f.forges);
      setError('');
    } catch (err) {
      setError(message(err));
    }
  }

  onSettled(() => {
    void load();
  });

  const put = (t: Tracker) => setTrackers((list) => [...list.filter((x) => x.id !== t.id), t].sort((a, b) => a.created_at.localeCompare(b.created_at)));

  async function run(fn: () => Promise<void>): Promise<void> {
    setBusy(true);
    try {
      await fn();
      setError('');
    } catch (err) {
      setError(message(err));
    } finally {
      setBusy(false);
    }
  }

  const create = (kind: TrackerKind, cfg: Record<string, string>) => {
    const projectId = props.project.id;
    return run(async () => {
      put(await trackerApi.create(projectId, kind, cfg));
      setAdding(null);
    });
  };

  const saveConfig = (t: Tracker, cfg: Record<string, string>) =>
    run(async () => {
      put(await trackerApi.update(t.id, { config: cfg }));
      setEditing(null);
    });

  /** Shows the switch's new state at once; the hub's answer (or the old row, on a refusal) replaces it. */
  const setEnabled = (t: Tracker, enabled: boolean) => {
    put({ ...t, enabled });
    return run(async () => {
      try {
        put(await trackerApi.update(t.id, { enabled }));
      } catch (err) {
        put(t);
        throw err;
      }
    });
  };

  async function remove(t: Tracker): Promise<void> {
    const ok = await app.confirmDialog.confirm({
      title: 'Remove this tracker?',
      message: `Stop syncing ${trackerSummary(t)}? Issues it made stay in Syre.`,
      confirmLabel: 'Remove tracker',
      danger: true,
    });
    if (ok) await run(async () => {
      await trackerApi.delete(t.id);
      setTrackers((list) => list.filter((x) => x.id !== t.id));
    });
  }

  async function sync(t: Tracker): Promise<void> {
    setBusy(true);
    try {
      put(await trackerApi.sync(t.id));
      setSyncErrors((m) => ({ ...m, [t.id]: '' }));
    } catch (err) {
      const row = err instanceof ApiError ? (err.details['tracker'] as Tracker | undefined) : undefined;
      if (row?.id) put(row);
      setSyncErrors((m) => ({ ...m, [t.id]: message(err) }));
    } finally {
      setBusy(false);
    }
  }

  const forgeOf = (host: string) => forges().find((f) => f.host === host);

  return (
    <ModalDialog
      open={true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="sy-trackers-title"
      panelClass="w-[min(48rem,calc(100vw-2rem))] rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-4 sm:p-5 max-h-[90vh] overflow-y-auto"
      testId="trackers-dialog"
    >
      <Contained name="This dialog">
        <div class="flex flex-col gap-3 fs-12">
          <div data-dialog-header="" class="flex items-start gap-3">
            <div class="flex-1 min-w-0">
              <h2 id="sy-trackers-title" class="m-0 fs-15 font-semibold">
                Trackers · {props.project.name}
              </h2>
              <p class="m-0 mt-1 fs-12 text-[var(--sy-text-muted)]">
                Keep the project&apos;s issues in sync with a tracker your team already uses. The hub polls it every 30
                seconds; Syre stays the source of truth for what runs.
              </p>
            </div>
            <button type="button" class="sy-icon-btn" aria-label="Close" onClick={() => props.onClose()}>
              <Icon name="close" size={15} />
            </button>
          </div>
          <Show when={error()}>
            {(e) => (
              <p class="m-0 text-[var(--sy-red)] break-words" role="alert" data-testid="trackers-error">
                {e()}
              </p>
            )}
          </Show>
          <ul class="m-0 p-0 list-none flex flex-col gap-2" data-testid="trackers-list">
            <For each={trackers()} keyed={(t) => t.id} fallback={<li class="text-[var(--sy-text-muted)]">No trackers yet.</li>}>
              {(t) => {
                const host = createMemo(() => tokenHost(t().kind, parseConfig(t())));
                return (
                  <li class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-3 flex flex-col gap-1.5 min-w-0" data-testid="tracker" data-kind={t().kind}>
                    <div class="flex flex-wrap items-center gap-2">
                      <span class="fs-13 font-semibold text-[var(--sy-text)]">{trackerKindLabel(t().kind)}</span>
                      <span class="font-mono-ide text-[var(--sy-text-secondary)] break-all">{trackerSummary(t())}</span>
                      <Show when={!t().enabled}>
                        <ToneChip tone="muted">paused</ToneChip>
                      </Show>
                    </div>
                    <div class="flex flex-wrap gap-x-3 gap-y-1 fs-11.5 text-[var(--sy-text-muted)]">
                      <span>
                        pulled{' '}
                        {t().last_pull_at ? (
                          <time datetime={t().last_pull_at} title={absoluteTime(t().last_pull_at)}>
                            {ago(t().last_pull_at, now())}
                          </time>
                        ) : (
                          'never'
                        )}
                      </span>
                      <span>
                        pushed{' '}
                        {t().last_push_at ? (
                          <time datetime={t().last_push_at} title={absoluteTime(t().last_push_at)}>
                            {ago(t().last_push_at, now())}
                          </time>
                        ) : (
                          'never'
                        )}
                      </span>
                    </div>
                    <Show when={syncErrors()[t().id] || t().last_error}>
                      {(e) => (
                        <p class="m-0 fs-11.5 text-[var(--sy-red)] break-words" role="alert" data-testid="tracker-error">
                          {e()}
                        </p>
                      )}
                    </Show>
                    <Show when={host()}>{(h) => <TokenRow host={h()} forge={forgeOf(h())} onSaved={() => void load()} />}</Show>
                    <Show
                      when={editing() === t().id}
                      fallback={
                        <div class="flex flex-wrap items-center gap-1.5">
                          <button type="button" class="sy-btn sy-btn-sm" data-testid="tracker-sync" disabled={busy()} onClick={() => void sync(t())}>
                            Sync now
                          </button>
                          <label class="inline-flex items-center gap-1.5 fs-11.5 text-[var(--sy-text-secondary)]">
                            <input
                              type="checkbox"
                              role="switch"
                              checked={t().enabled}
                              disabled={busy()}
                              aria-label={`Sync ${trackerSummary(t())}`}
                              onChange={(e) => void setEnabled(t(), e.currentTarget.checked)}
                            />
                            Syncing
                          </label>
                          <span class="flex-1" />
                          <button type="button" class="sy-btn sy-btn-sm" onClick={() => setEditing(t().id)}>
                            Edit
                          </button>
                          <button type="button" class="sy-btn sy-btn-sm text-[var(--sy-red)]" disabled={busy()} onClick={() => void remove(t())}>
                            Remove
                          </button>
                        </div>
                      }
                    >
                      <ConfigEditor
                        kind={t().kind}
                        initial={parseConfig(t())}
                        submitLabel="Save (pulls everything again)"
                        busy={busy()}
                        onSave={(cfg) => void saveConfig(t(), cfg)}
                        onCancel={() => setEditing(null)}
                      />
                    </Show>
                  </li>
                );
              }}
            </For>
          </ul>
          <Show
            when={adding()}
            fallback={
              <div class="flex flex-wrap items-center gap-1.5">
                <span class="text-[var(--sy-text-muted)]">Connect</span>
                <For each={TRACKER_KINDS} keyed={(k) => k}>
                  {(k) => (
                    <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid={`tracker-add-${k()}`} onClick={() => setAdding(k())}>
                      {trackerKindLabel(k())}
                    </button>
                  )}
                </For>
              </div>
            }
          >
            {(kind) => (
              <div class="flex flex-col gap-1.5">
                <div class="fs-12.5 font-semibold text-[var(--sy-text)]">New {trackerKindLabel(kind())} tracker</div>
                <ConfigEditor
                  kind={kind()}
                  initial={{}}
                  submitLabel="Connect"
                  busy={busy()}
                  onSave={(cfg) => void create(kind(), cfg)}
                  onCancel={() => setAdding(null)}
                />
              </div>
            )}
          </Show>
        </div>
      </Contained>
    </ModalDialog>
  );
}

export default TrackersDialog;
