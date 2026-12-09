import { For, Show, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { Project } from '../../core/models/syre.models';
import { Contained } from '../../shared/Contained';
import { displayId } from '../../shared/DisplayId';
import { Icon } from '../../shared/Icon';
import { ModalDialog } from '../../shared/ModalDialog';
import { ToneChip } from '../../shared/ToneChip';
import { safeHttpUrl } from '../../shared/safe-url';
import {
  ALERT_SOURCE_KINDS,
  type AlertSource,
  type AlertSourceKind,
  MATCH_OPS,
  type MatchOp,
  type SourceForm,
  credentialFields,
  emptySourceForm,
  intervalText,
  labelPairs,
  matcherText,
  newMatcher,
  newRoute,
  pollStatus,
  sourceFormOf,
  sourceInputOf,
  sourceKindLabel,
  unmappedRisk,
  urlPlaceholder,
  validateSourceForm,
} from './alert.models';
import { absoluteTime, timeAgo } from '../../shared/duration';

const SECRET_LABELS = {
  username: 'User name',
  password: 'Password',
  token: 'Token',
  api_key: 'API key',
  app_key: 'Application key',
} as const;

/** The create or edit form of a source. */
function SourceEditor(props: { project: Project; source?: AlertSource; onDone: () => void }) {
  const app = useApp();
  const envs = createMemo(() => app.deploys.environmentsFor(props.project.id));
  const envName = (id: string) => envs().find((e) => e.id === id)?.name ?? id;
  const [form, setForm] = createSignal<SourceForm>(() => (props.source ? sourceFormOf(props.source, envName) : emptySourceForm()));
  const [touched, setTouched] = createSignal(false);
  const [saving, setSaving] = createSignal(false);
  const [serverError, setServerError] = createSignal('');
  const errors = createMemo(() => validateSourceForm(form()));
  const shown = (k: keyof ReturnType<typeof errors>) => (touched() ? errors()[k] : undefined);
  const fields = createMemo(() => credentialFields(form().kind));

  function set<K extends keyof SourceForm>(k: K, v: SourceForm[K]): void {
    setForm((f) => ({ ...f, [k]: v }));
  }

  function setRoute(id: number, patch: Partial<SourceForm['routes'][number]>): void {
    setForm((f) => ({ ...f, routes: f.routes.map((r) => (r.id === id ? { ...r, ...patch } : r)) }));
  }

  async function submit(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    setTouched(true);
    if (Object.keys(errors()).length) return;
    setSaving(true);
    setServerError('');
    const err = props.source
      ? await app.alerts.update(props.source.id, sourceInputOf(form()))
      : await app.alerts.create(sourceInputOf(form(), props.project.id));
    setSaving(false);
    if (err) setServerError(err);
    else props.onDone();
  }

  const input = (k: 'name' | 'url' | 'interval', label: string, placeholder: string, mono = false) => (
    <label class="flex flex-col gap-1 min-w-0">
      <span class="fs-11.5 text-[var(--sy-text-secondary)]">{label}</span>
      <input
        class={['sy-field sy-field-sm w-full', { 'font-mono-ide': mono }]}
        placeholder={placeholder}
        data-testid={`alert-${k}`}
        aria-invalid={shown(k) ? 'true' : undefined}
        value={form()[k]}
        onInput={(e) => set(k, e.currentTarget.value)}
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
    <form class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] p-3 flex flex-col gap-3 fs-12" data-testid="alert-editor" onSubmit={(e) => void submit(e)} novalidate>
      <div class="grid gap-3 sm:grid-cols-2">
        {input('name', 'Name', 'prod alerts')}
        <label class="flex flex-col gap-1">
          <span class="fs-11.5 text-[var(--sy-text-secondary)]">Kind</span>
          <select
            class="sy-field sy-field-sm"
            data-testid="alert-kind"
            disabled={!!props.source}
            value={form().kind}
            onChange={(e) => set('kind', e.currentTarget.value as AlertSourceKind)}
          >
            <For each={ALERT_SOURCE_KINDS} keyed={(k) => k}>
              {(k) => <option value={k()}>{sourceKindLabel(k())}</option>}
            </For>
          </select>
        </label>
        {input('url', 'URL', urlPlaceholder(form().kind), true)}
        <label class="flex flex-col gap-1">
          <span class="fs-11.5 text-[var(--sy-text-secondary)]">Environment</span>
          <select class="sy-field sy-field-sm" data-testid="alert-environment" value={form().environment} onChange={(e) => set('environment', e.currentTarget.value)}>
            <option value="">None: each route names its own</option>
            <For each={envs()} keyed={(e) => e.id}>
              {(e) => (
                <option value={e().name} selected={form().environment === e().name}>
                  {e().name}
                </option>
              )}
            </For>
          </select>
        </label>
        {input('interval', 'Poll every', '60s', true)}
        <label class="inline-flex items-center gap-2 self-end pb-1 text-[var(--sy-text)]">
          <input type="checkbox" data-testid="alert-enabled" checked={form().enabled} onChange={(e) => set('enabled', e.currentTarget.checked)} />
          Polled
        </label>
      </div>

      <fieldset class="m-0 p-0 border-0 flex flex-col gap-1.5">
        <legend class="fs-11.5 text-[var(--sy-text-secondary)] mb-1">
          Credentials{' '}
          <Show when={props.source?.has_secret}>
            <ToneChip tone="ok" testId="alert-stored">
              stored
            </ToneChip>
          </Show>
        </legend>
        <div class="grid gap-2 sm:grid-cols-2">
          <For each={fields()} keyed={(f) => f}>
            {(f) => (
              <label class="flex flex-col gap-1">
                <span class="fs-11 text-[var(--sy-text-muted)]">{SECRET_LABELS[f()]}</span>
                <Show
                  when={f() === 'username'}
                  fallback={
                    <input
                      type="password"
                      autocomplete="off"
                      class="sy-field sy-field-sm"
                      data-testid={`alert-secret-${f()}`}
                      placeholder={props.source?.has_secret ? 'stored: leave empty to keep' : ''}
                      value={f() === 'password' ? form().password : f() === 'token' ? form().token : f() === 'api_key' ? form().apiKey : form().appKey}
                      onInput={(e) => {
                        const v = e.currentTarget.value;
                        const key = f() === 'password' ? 'password' : f() === 'token' ? 'token' : f() === 'api_key' ? 'apiKey' : 'appKey';
                        set(key, v);
                      }}
                    />
                  }
                >
                  <input
                    class="sy-field sy-field-sm"
                    autocomplete="off"
                    data-testid="alert-username"
                    value={form().username}
                    onInput={(e) => set('username', e.currentTarget.value)}
                  />
                </Show>
              </label>
            )}
          </For>
        </div>
        <Show when={props.source?.has_secret}>
          <label class="inline-flex items-center gap-2 fs-11.5 text-[var(--sy-text-secondary)]">
            <input type="checkbox" checked={form().clearCredentials} onChange={(e) => set('clearCredentials', e.currentTarget.checked)} />
            Forget the stored credentials
          </label>
        </Show>
        <p class="m-0 fs-11 text-[var(--sy-text-muted)]">Sealed with the hub&apos;s key; never shown again or sent to an agent.</p>
      </fieldset>

      <fieldset class="m-0 p-0 border-0 flex flex-col gap-1.5">
        <legend class="fs-11.5 text-[var(--sy-text-secondary)] mb-1">Routes: which alerts are which service</legend>
        <Show when={form().routes.length === 0}>
          <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">
            None: every alert, its service from its <span class="font-mono-ide">service</span> label, in the source&apos;s environment.
          </p>
        </Show>
        <ul class="m-0 p-0 list-none flex flex-col gap-2" data-testid="alert-routes">
          <For each={form().routes} keyed={(r) => r.id}>
            {(r, i) => (
              <li class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-2)] p-2 flex flex-col gap-1.5" data-testid="alert-route">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span class="fs-11 text-[var(--sy-text-muted)]">Route {i() + 1}</span>
                  <select
                    class="sy-field sy-field-sm"
                    aria-label={`Environment of route ${i() + 1}`}
                    value={r().environment}
                    onChange={(e) => setRoute(r().id, { environment: e.currentTarget.value })}
                  >
                    <option value="">The source&apos;s environment</option>
                    <For each={envs()} keyed={(e) => e.id}>
                      {(e) => (
                        <option value={e().name} selected={r().environment === e().name}>
                          {e().name}
                        </option>
                      )}
                    </For>
                  </select>
                  <input
                    class="sy-field sy-field-sm w-28"
                    placeholder="service"
                    aria-label={`Service of route ${i() + 1}`}
                    value={r().service}
                    onInput={(e) => setRoute(r().id, { service: e.currentTarget.value })}
                  />
                  <input
                    class="sy-field sy-field-sm w-32 font-mono-ide"
                    placeholder="or label: service"
                    aria-label={`Service label of route ${i() + 1}`}
                    value={r().serviceLabel}
                    onInput={(e) => setRoute(r().id, { serviceLabel: e.currentTarget.value })}
                  />
                  <span class="flex-1" />
                  <button
                    type="button"
                    class="sy-icon-btn sy-icon-btn-sm"
                    aria-label={`Remove route ${i() + 1}`}
                    onClick={() => setForm((f) => ({ ...f, routes: f.routes.filter((x) => x.id !== r().id) }))}
                  >
                    <Icon name="x" size={10} />
                  </button>
                </div>
                <ul class="m-0 p-0 list-none flex flex-col gap-1">
                  <For each={r().match} keyed={(m) => m.id}>
                    {(m, j) => (
                      <li class="flex flex-wrap items-center gap-1.5">
                        <input
                          class="sy-field sy-field-sm w-28 font-mono-ide"
                          placeholder="label"
                          aria-label={`Label of matcher ${j() + 1} of route ${i() + 1}`}
                          data-testid="alert-matcher-label"
                          value={m().label}
                          onInput={(e) => setRoute(r().id, { match: r().match.map((x) => (x.id === m().id ? { ...x, label: e.currentTarget.value } : x)) })}
                        />
                        <select
                          class="sy-field sy-field-sm font-mono-ide"
                          aria-label={`Operator of matcher ${j() + 1} of route ${i() + 1}`}
                          value={m().op}
                          onChange={(e) =>
                            setRoute(r().id, { match: r().match.map((x) => (x.id === m().id ? { ...x, op: e.currentTarget.value as MatchOp } : x)) })
                          }
                        >
                          <For each={MATCH_OPS} keyed={(o) => o}>
                            {(o) => <option value={o()}>{o()}</option>}
                          </For>
                        </select>
                        <input
                          class="sy-field sy-field-sm w-40 font-mono-ide"
                          placeholder="value"
                          aria-label={`Value of matcher ${j() + 1} of route ${i() + 1}`}
                          data-testid="alert-matcher-value"
                          value={m().value}
                          onInput={(e) => setRoute(r().id, { match: r().match.map((x) => (x.id === m().id ? { ...x, value: e.currentTarget.value } : x)) })}
                        />
                        <button
                          type="button"
                          class="sy-icon-btn sy-icon-btn-sm"
                          aria-label={`Remove matcher ${j() + 1} of route ${i() + 1}`}
                          onClick={() => setRoute(r().id, { match: r().match.filter((x) => x.id !== m().id) })}
                        >
                          <Icon name="x" size={10} />
                        </button>
                      </li>
                    )}
                  </For>
                </ul>
                <button
                  type="button"
                  class="sy-btn sy-btn-sm self-start"
                  data-testid="alert-add-matcher"
                  onClick={() => setRoute(r().id, { match: [...r().match, newMatcher()] })}
                >
                  <Icon name="plus" size={11} />
                  Matcher
                </button>
              </li>
            )}
          </For>
        </ul>
        <button
          type="button"
          class="sy-btn sy-btn-sm self-start"
          data-testid="alert-add-route"
          onClick={() => setForm((f) => ({ ...f, routes: [...f.routes, newRoute()] }))}
        >
          <Icon name="plus" size={11} />
          Route
        </button>
        <Show when={shown('routes')}>
          {(m) => (
            <span class="fs-11 text-[var(--sy-red)]" role="alert">
              {m()}
            </span>
          )}
        </Show>
        <Show when={unmappedRisk(form())}>
          <span class="fs-11 text-[var(--sy-amber)]">
            With no environment, an alert a route does not place in one is counted as unmapped and opens no incident.
          </span>
        </Show>
      </fieldset>

      <Show when={serverError()}>
        {(e) => (
          <p class="m-0 fs-12 text-[var(--sy-red)] break-words" role="alert" data-testid="alert-server-error">
            {e()}
          </p>
        )}
      </Show>
      <div class="flex justify-end gap-2">
        <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.onDone()}>
          Cancel
        </button>
        <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="alert-save" disabled={saving()}>
          {props.source ? 'Save' : 'Add source'}
        </button>
      </div>
    </form>
  );
}

/** One source: what it polls, its last poll, what fires, and its actions. */
function SourceRow(props: { project: Project; source: AlertSource; now: number; onEdit: () => void }) {
  const app = useApp();
  const [open, setOpen] = createSignal(false);
  const [pollError, setPollError] = createSignal('');
  const status = createMemo(() => pollStatus(props.source, props.now));
  const busy = createMemo(() => !!app.alerts.busy()[props.source.id]);
  const firing = createMemo(() => app.alerts.firing(props.source.id));
  const envName = createMemo(
    () => app.deploys.environmentsFor(props.project.id).find((e) => e.id === props.source.environment_id)?.name,
  );

  async function poll(): Promise<void> {
    setPollError(await app.alerts.poll(props.source));
    setOpen(true);
  }

  async function remove(): Promise<void> {
    const ok = await app.confirmDialog.confirm({
      title: 'Delete this alert source?',
      message: `Delete ${props.source.name}? What it has firing is reported stopped; its incidents resolve as usual.`,
      confirmLabel: 'Delete source',
      danger: true,
    });
    if (ok) void app.alerts.delete(props.source);
  }

  function toggle(): void {
    const next = !open();
    setOpen(next);
    if (next) void app.alerts.loadDetail(props.source.id);
  }

  const incidentHref = (id: string | undefined) => {
    const inc = id ? app.incidents.incident(id) : undefined;
    return safeHttpUrl(inc ? `/ship/${inc.sid}` : '/ship');
  };

  return (
    <li class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] p-3 flex flex-col gap-1.5 fs-12 min-w-0" data-testid="alert-source" data-source={props.source.sid}>
      <div class="flex flex-wrap items-center gap-2">
        <span class="fs-13 font-semibold text-[var(--sy-text)]">{props.source.name}</span>
        <span class="text-[var(--sy-text-secondary)]">{sourceKindLabel(props.source.kind)}</span>
        <ToneChip tone={status().tone} testId="alert-status">
          {status().text}
        </ToneChip>
        <Show when={props.source.has_secret}>
          <ToneChip tone="muted">credentials stored</ToneChip>
        </Show>
        <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">{displayId(props.source.sid)}</span>
      </div>
      <div class="flex flex-wrap items-center gap-x-3 gap-y-1 fs-11.5 text-[var(--sy-text-muted)]">
        <Show when={safeHttpUrl(props.source.url)} fallback={<span class="font-mono-ide break-all">{props.source.url}</span>}>
          {(u) => (
            <a class="font-mono-ide text-[var(--sy-blue)] hover:underline break-all" href={u()} target="_blank" rel="noopener noreferrer">
              {props.source.url}
            </a>
          )}
        </Show>
        <span>{envName() ? `in ${envName()}` : 'no environment of its own'}</span>
        <span>
          every <span class="font-mono-ide">{intervalText(props.source.interval_ms)}</span>
        </span>
        <Show when={props.source.last_poll_at}>
          {(t) => (
            <span data-testid="alert-last-poll">
              polled{' '}
              <time datetime={t()} title={absoluteTime(t())}>
                {timeAgo(t(), props.now)}
              </time>
            </span>
          )}
        </Show>
        <Show when={props.source.unmapped > 0}>
          <span class="text-[var(--sy-amber)]">{props.source.unmapped} unmapped</span>
        </Show>
        <Show when={props.source.backoff_until && Date.parse(props.source.backoff_until) > props.now ? props.source.backoff_until : undefined}>
          {(t) => <span>left alone until {new Date(t()).toLocaleTimeString()}</span>}
        </Show>
      </div>
      <Show when={props.source.routes.some((r) => r.match?.length || r.environment || r.service)}>
        <ul class="m-0 p-0 list-none flex flex-col gap-0.5 fs-11 text-[var(--sy-text-muted)]" aria-label="Routes">
          <For each={props.source.routes} keyed={false}>
            {(r) => (
              <li class="font-mono-ide break-all">
                {(r().match ?? []).map(matcherText).join(', ') || 'every alert'} → {r().environment || envName() || '?'} /{' '}
                {r().service || `label ${r().service_label || 'service'}`}
              </li>
            )}
          </For>
        </ul>
      </Show>
      <Show when={pollError() || props.source.last_error}>
        {(e) => (
          <p class="m-0 fs-11.5 text-[var(--sy-red)] break-words" role="alert" data-testid="alert-error">
            {e()}
          </p>
        )}
      </Show>
      <div class="flex flex-wrap items-center gap-1.5">
        <button type="button" class="sy-btn sy-btn-sm" data-testid="alert-poll" disabled={busy()} onClick={() => void poll()}>
          Poll now
        </button>
        <button type="button" class="sy-btn sy-btn-sm" data-testid="alert-firing-toggle" aria-expanded={open() ? 'true' : 'false'} onClick={toggle}>
          Firing · {props.source.firing}
        </button>
        <span class="flex-1" />
        <button type="button" class="sy-btn sy-btn-sm" data-testid="alert-edit" onClick={() => props.onEdit()}>
          Edit
        </button>
        <button type="button" class="sy-btn sy-btn-sm text-[var(--sy-red)]" data-testid="alert-delete" disabled={busy()} onClick={() => void remove()}>
          Delete
        </button>
      </div>
      <Show when={open()}>
        <ul class="m-0 p-0 list-none flex flex-col gap-1.5" data-testid="alert-firing" aria-label={`What ${props.source.name} has firing`}>
          <For each={firing() ?? []} keyed={(f) => f.key} fallback={<li class="fs-11.5 text-[var(--sy-text-muted)]">Nothing fires now.</li>}>
            {(f) => (
              <li class="flex flex-col gap-1 border-t border-[var(--sy-hairline)] pt-1.5 min-w-0" data-firing={f().service}>
                <div class="flex flex-wrap items-center gap-2 fs-11.5">
                  <span class="font-semibold text-[var(--sy-text)]">{f().service}</span>
                  <span class="text-[var(--sy-text-muted)]">
                    since{' '}
                    <time datetime={f().since} title={absoluteTime(f().since)}>
                      {timeAgo(f().since, props.now)}
                    </time>
                  </span>
                  <Show when={f().incident_id}>
                    <a class="text-[var(--sy-blue)] hover:underline" href={incidentHref(f().incident_id)} data-testid="alert-incident">
                      Incident
                    </a>
                  </Show>
                </div>
                <ul class="m-0 p-0 list-none flex flex-wrap gap-1" aria-label="Labels">
                  <For each={labelPairs(f().labels)} keyed={(l) => l.key}>
                    {(l) => (
                      <li class="rounded-full bg-[var(--sy-raised)] px-2 py-0.5 font-mono-ide fs-10.5 text-[var(--sy-text-secondary)] break-all">
                        {l().key}={l().value}
                      </li>
                    )}
                  </For>
                </ul>
                <Show when={f().detail}>{(d) => <span class="fs-11 text-[var(--sy-text-muted)] break-words">{d()}</span>}</Show>
              </li>
            )}
          </For>
        </ul>
      </Show>
    </li>
  );
}

export interface AlertSourcesDialogProps {
  project: Project;
  onClose: () => void;
}

/**
 * Projects and repos → a project's alert sources (docs/design/alerts.md): the Alertmanager,
 * Datadog or Grafana it polls, how often, its routes (label matchers to an environment and a
 * service), its sealed credentials (write-only), its last poll, and what fires now with a
 * link to its incident. Poll now asks at once.
 */
export function AlertSourcesDialog(props: AlertSourcesDialogProps) {
  const app = useApp();
  const [editing, setEditing] = createSignal<AlertSource | 'new' | null>(null);
  const sources = createMemo(() => app.alerts.sourcesFor(props.project.id));
  const now = () => Date.now();

  onSettled(() => {
    void app.alerts.loadProject(props.project.id);
    void app.deploys.loadEnvironments(props.project.id);
  });

  return (
    <ModalDialog
      open={true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy="sy-alerts-title"
      panelClass="w-[min(48rem,calc(100vw-2rem))] rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-4 sm:p-5 max-h-[90vh] overflow-y-auto"
      testId="alert-sources-dialog"
    >
      <Contained name="This dialog">
        <div class="flex flex-col gap-3">
          <div data-dialog-header="" class="flex items-start gap-3">
            <div class="flex-1 min-w-0">
              <h2 id="sy-alerts-title" class="m-0 fs-15 font-semibold">
                Alert sources · {props.project.name}
              </h2>
              <p class="m-0 mt-1 fs-12 text-[var(--sy-text-muted)]">
                Alerting systems the hub polls. An alert that fires for one of the project&apos;s services is an
                incident, like a failing check: one issue, and a rollback inside a deploy&apos;s watch window.
              </p>
            </div>
            <button type="button" class="sy-icon-btn" aria-label="Close" onClick={() => props.onClose()}>
              <Icon name="close" size={15} />
            </button>
          </div>
          <Show when={app.alerts.error()}>
            {(e) => (
              <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert">
                {e()}
              </p>
            )}
          </Show>
          <Show when={editing() === 'new'}>
            <SourceEditor project={props.project} onDone={() => setEditing(null)} />
          </Show>
          <ul class="m-0 p-0 list-none flex flex-col gap-2" data-testid="alert-sources">
            <For
              each={sources()}
              keyed={(s) => s.id}
              fallback={<li class="fs-12 text-[var(--sy-text-muted)]">No alert sources yet.</li>}
            >
              {(s) => (
                <Show
                  when={editing() !== 'new' && (editing() as AlertSource | null)?.id === s().id}
                  fallback={<SourceRow project={props.project} source={s()} now={now()} onEdit={() => setEditing(s())} />}
                >
                  <SourceEditor project={props.project} source={editing() as AlertSource} onDone={() => setEditing(null)} />
                </Show>
              )}
            </For>
          </ul>
          <Show when={editing() === null}>
            <button type="button" class="sy-btn sy-btn-sm sy-btn-soft self-start" data-testid="alert-new" onClick={() => setEditing('new')}>
              <Icon name="plus" size={11} />
              Alert source
            </button>
          </Show>
        </div>
      </Contained>
    </ModalDialog>
  );
}

export default AlertSourcesDialog;
