import { For, Show, createMemo, createSignal, createUniqueId } from 'solid-js';
import type { JSX } from '@solidjs/web';
import { useApp } from '../../core/app-context';
import { repoBelongsToProject } from '../../core/models/syre.models';
import { Contained } from '../../shared/Contained';
import { ModalDialog } from '../../shared/ModalDialog';
import { isHostedRepo } from '../githost/githost';
import {
  DEFAULTS,
  MAINTENANCE_KINDS,
  type MaintenanceKind,
  type ScheduleForm,
  type ScheduleView,
  changeOf,
  defaultInterval,
  emptyForm,
  formOf,
  kindHint,
  kindLabel,
  requestOf,
  runsOn,
  validateForm,
} from './maintenance.models';

export interface ScheduleDialogProps {
  projectId: string;
  /** The schedule to edit (absent: a new one). */
  schedule?: ScheduleView;
  onClose: () => void;
}

/** A labelled field with its error under it. */
function Field(props: { id: string; label: string; error?: string; hint?: string; children: JSX.Element }) {
  return (
    <div class="flex flex-col gap-1 min-w-0">
      <label for={props.id} class="fs-11.5 text-[var(--sy-text-secondary)]">
        {props.label}
      </label>
      {props.children}
      <Show when={props.hint && !props.error}>
        <span class="fs-11 text-[var(--sy-text-muted)]">{props.hint}</span>
      </Show>
      <Show when={props.error}>
        {(e) => (
          <span id={`${props.id}-error`} class="fs-11 text-[var(--sy-red)]" role="alert">
            {e()}
          </span>
        )}
      </Show>
    </div>
  );
}

/**
 * Make or change a maintenance schedule (docs/design/maintenance.md): the kind (a closed set),
 * where it runs (the hub or a machine, as the kind allows), how often, and the kind's own
 * fields with the hub's defaults as placeholders. The form checks what the hub checks; the
 * hub's refusal (a duplicate, a machine that is not Linux) shows as it says it.
 */
export function ScheduleDialog(props: ScheduleDialogProps) {
  const app = useApp();
  const uid = createUniqueId();
  const editing = () => !!props.schedule;
  const [form, setForm] = createSignal<ScheduleForm>(() => (props.schedule ? formOf(props.schedule) : emptyForm('disk')));
  const [touched, setTouched] = createSignal(false);
  const [saving, setSaving] = createSignal(false);
  const [serverError, setServerError] = createSignal('');

  const errors = createMemo(() => validateForm(form()));
  const shown = (k: keyof ScheduleForm) => (touched() ? errors()[k] : undefined);
  const where = createMemo(() => runsOn(form().kind));
  const machines = createMemo(() =>
    app.fleet
      .workers()
      .filter((w) => form().kind === 'disk' || form().kind === 'tls' || w.os === 'linux')
      .sort((a, b) => a.name.localeCompare(b.name)),
  );
  const repos = createMemo(() => app.fleet.repos().filter((r) => repoBelongsToProject(r, props.projectId)));
  const hostedRepos = createMemo(() => repos().filter((r) => isHostedRepo(r)));
  const envs = createMemo(() => app.deploys.environmentsFor(props.projectId));

  function set<K extends keyof ScheduleForm>(key: K, value: ScheduleForm[K]): void {
    setForm((f) => ({ ...f, [key]: value }));
  }

  function setKind(kind: MaintenanceKind): void {
    setForm((f) => {
      const on = runsOn(kind);
      const machine = f.machine === 'hub' ? (on.hub ? 'hub' : '') : on.machine ? f.machine : on.hub ? 'hub' : '';
      return { ...f, kind, machine };
    });
  }

  const id = (name: string) => `${uid}-${name}`;
  const described = (name: keyof ScheduleForm) => (shown(name) ? `${id(name)}-error` : undefined);

  async function submit(ev: SubmitEvent): Promise<void> {
    ev.preventDefault();
    setTouched(true);
    if (Object.keys(errors()).length > 0) return;
    setSaving(true);
    setServerError('');
    const err = props.schedule
      ? await app.maintenance.update(props.schedule.id, changeOf(form()))
      : await app.maintenance.create(requestOf(props.projectId, form()));
    setSaving(false);
    if (err) setServerError(err);
    else props.onClose();
  }

  const numberInput = (name: keyof ScheduleForm, placeholder: number | string, step = '1') => (
    <input
      id={id(name)}
      type="text"
      inputmode={step === '1' ? 'numeric' : 'decimal'}
      class="sy-field sy-field-sm w-28"
      placeholder={String(placeholder)}
      aria-invalid={shown(name) ? 'true' : undefined}
      aria-describedby={described(name)}
      data-testid={`maint-${name}`}
      value={String(form()[name])}
      onInput={(e) => set(name, e.currentTarget.value as never)}
    />
  );

  const textInput = (name: keyof ScheduleForm, placeholder: string, mono = true) => (
    <input
      id={id(name)}
      class={['sy-field sy-field-sm w-full', { 'font-mono-ide': mono }]}
      placeholder={placeholder}
      aria-invalid={shown(name) ? 'true' : undefined}
      aria-describedby={described(name)}
      data-testid={`maint-${name}`}
      value={String(form()[name])}
      onInput={(e) => set(name, e.currentTarget.value as never)}
    />
  );

  return (
    <ModalDialog
      open={true}
      onOpenChange={(next) => {
        if (!next) props.onClose();
      }}
      labelledBy={id('title')}
      panelClass="w-[min(36rem,calc(100vw-2rem))] rounded-[var(--sy-radius-xl)] bg-[var(--sy-surface-2)] p-4 sm:p-5 max-h-[90vh] overflow-y-auto"
      testId="maintenance-dialog"
    >
      <Contained name="This dialog">
        <form class="flex flex-col gap-3 fs-12" onSubmit={(e) => void submit(e)} novalidate>
          <h2 id={id('title')} class="m-0 fs-15 font-semibold text-[var(--sy-text)]" data-dialog-header="">
            {editing() ? `Change ${props.schedule?.what}` : 'New maintenance check'}
          </h2>

          <fieldset class="m-0 p-0 border-0 flex flex-col gap-1.5" disabled={editing()}>
            <legend class="fs-11.5 text-[var(--sy-text-secondary)] mb-1">What it checks</legend>
            <div class="grid grid-cols-2 sm:grid-cols-3 gap-1.5" role="radiogroup" aria-label="Kind">
              <For each={MAINTENANCE_KINDS} keyed={(k) => k}>
                {(k) => (
                  <label
                    class={[
                      'flex items-center gap-1.5 rounded-[var(--sy-radius-md)] px-2 py-1.5 cursor-pointer',
                      {
                        'bg-[var(--sy-raised)] text-[var(--sy-text)]': form().kind === k(),
                        'text-[var(--sy-text-secondary)] hover:bg-[var(--sy-raised)]': form().kind !== k(),
                      },
                    ]}
                  >
                    <input
                      type="radio"
                      name={id('kind')}
                      value={k()}
                      data-testid={`maint-kind-${k()}`}
                      checked={form().kind === k()}
                      onChange={() => setKind(k())}
                    />
                    {kindLabel(k())}
                  </label>
                )}
              </For>
            </div>
            <p class="m-0 fs-11 text-[var(--sy-text-muted)]">{kindHint(form().kind)}</p>
          </fieldset>

          <div class="grid gap-3 sm:grid-cols-2">
            <Field id={id('machine')} label="Runs on" error={shown('machine')}>
              <select
                id={id('machine')}
                class="sy-field sy-field-sm w-full"
                data-testid="maint-machine"
                aria-describedby={described('machine')}
                value={form().machine}
                onChange={(e) => set('machine', e.currentTarget.value)}
              >
                <Show when={where().hub}>
                  <option value="hub">The hub</option>
                </Show>
                <Show when={where().machine}>
                  <Show when={!where().hub}>
                    <option value="">Pick a machine…</option>
                  </Show>
                  <For each={machines()} keyed={(w) => w.id}>
                    {(w) => (
                      <option value={w().id} selected={form().machine === w().id}>
                        {w().name}
                        {w().os ? ` (${w().os})` : ''}
                      </option>
                    )}
                  </For>
                </Show>
              </select>
            </Field>
            <Field
              id={id('interval')}
              label="Every"
              error={shown('interval')}
              hint={`"90m", "6h", "7d" (default ${defaultInterval(form().kind)})`}
            >
              {textInput('interval', defaultInterval(form().kind))}
            </Field>
          </div>

          <Show when={form().kind === 'disk'}>
            <div class="grid gap-3 sm:grid-cols-2">
              <div class="sm:col-span-2">
                <Field
                  id={id('path')}
                  label="Path (optional)"
                  error={shown('path')}
                  hint="The filesystem holding it; empty: the machine's root, or the hub's data directory."
                >
                  {textInput('path', '/var/lib')}
                </Field>
              </div>
              <Field id={id('warnPercent')} label="Warn at % used" error={shown('warnPercent')}>
                {numberInput('warnPercent', DEFAULTS.disk.warn_percent, 'any')}
              </Field>
              <Field id={id('failPercent')} label="Fail at % used" error={shown('failPercent')}>
                {numberInput('failPercent', DEFAULTS.disk.fail_percent, 'any')}
              </Field>
              <Field id={id('warnFreeGiB')} label="Warn under GiB free (optional)" error={shown('warnFreeGiB')}>
                {numberInput('warnFreeGiB', 'off', 'any')}
              </Field>
              <Field id={id('failFreeGiB')} label="Fail under GiB free (optional)" error={shown('failFreeGiB')}>
                {numberInput('failFreeGiB', 'off', 'any')}
              </Field>
            </div>
          </Show>

          <Show when={form().kind === 'tls'}>
            <div class="grid gap-3 sm:grid-cols-2">
              <Field id={id('address')} label="Server" error={shown('address')} hint="An https URL or host:port (443 by default).">
                {textInput('address', 'https://example.com')}
              </Field>
              <Field id={id('serverName')} label="Server name (optional)" hint="The name sent in the handshake.">
                {textInput('serverName', 'the address’s host')}
              </Field>
              <Field id={id('warnDays')} label="Warn with fewer days left" error={shown('warnDays')}>
                {numberInput('warnDays', DEFAULTS.tls.warn_days)}
              </Field>
              <Field id={id('failDays')} label="Fail with fewer days left" error={shown('failDays')}>
                {numberInput('failDays', DEFAULTS.tls.fail_days)}
              </Field>
            </div>
          </Show>

          <Show when={form().kind === 'backup'}>
            <div class="grid gap-3 sm:grid-cols-2">
              <div class="sm:col-span-2 flex flex-wrap gap-3" role="radiogroup" aria-label="What to check">
                <label class="inline-flex items-center gap-1.5">
                  <input
                    type="radio"
                    name={id('from')}
                    checked={form().backupFrom === 'dir'}
                    onChange={() => set('backupFrom', 'dir')}
                  />
                  syre backup archives in a directory
                </label>
                <label class="inline-flex items-center gap-1.5">
                  <input
                    type="radio"
                    name={id('from')}
                    checked={form().backupFrom === 'repo'}
                    onChange={() => set('backupFrom', 'repo')}
                  />
                  A hosted repo&apos;s mirror
                </label>
              </div>
              <div class="sm:col-span-2">
                <Show
                  when={form().backupFrom === 'dir'}
                  fallback={
                    <Field id={id('repo')} label="Hosted repo" error={shown('repo')}>
                      <select
                        id={id('repo')}
                        class="sy-field sy-field-sm w-full"
                        data-testid="maint-repo"
                        value={form().repo}
                        onChange={(e) => set('repo', e.currentTarget.value)}
                      >
                        <option value="">Pick a repo…</option>
                        <For each={hostedRepos()} keyed={(r) => r.id}>
                          {(r) => (
                            <option value={r().name} selected={form().repo === r().name}>
                              {r().name}
                            </option>
                          )}
                        </For>
                      </select>
                    </Field>
                  }
                >
                  <Field id={id('dir')} label="Directory on the hub" error={shown('dir')}>
                    {textInput('dir', '/var/backups/syre')}
                  </Field>
                </Show>
              </div>
              <Field id={id('warnHours')} label="Warn at hours old" error={shown('warnHours')}>
                {numberInput('warnHours', DEFAULTS.backup.warn_hours)}
              </Field>
              <Field id={id('failHours')} label="Fail at hours old" error={shown('failHours')}>
                {numberInput('failHours', DEFAULTS.backup.fail_hours)}
              </Field>
            </div>
          </Show>

          <Show when={form().kind === 'updates'}>
            <div class="grid gap-3 sm:grid-cols-2">
              <Field id={id('warnCount')} label="Warn at pending security updates" error={shown('warnCount')}>
                {numberInput('warnCount', DEFAULTS.updates.warn_count)}
              </Field>
              <Field id={id('failCount')} label="Fail at pending security updates" error={shown('failCount')}>
                {numberInput('failCount', DEFAULTS.updates.fail_count)}
              </Field>
            </div>
          </Show>

          <Show when={form().kind === 'drift'}>
            <div class="grid gap-3 sm:grid-cols-2">
              <Field id={id('driftRepo')} label="Repo (its runbook)" error={shown('driftRepo')}>
                <select
                  id={id('driftRepo')}
                  class="sy-field sy-field-sm w-full"
                  data-testid="maint-driftRepo"
                  value={form().driftRepo}
                  onChange={(e) => set('driftRepo', e.currentTarget.value)}
                >
                  <option value="">Pick a repo…</option>
                  <For each={repos()} keyed={(r) => r.id}>
                    {(r) => (
                      <option value={r().name} selected={form().driftRepo === r().name}>
                        {r().name}
                      </option>
                    )}
                  </For>
                </select>
              </Field>
              <Field id={id('driftEnvironment')} label="Environment it was applied to" error={shown('driftEnvironment')}>
                <select
                  id={id('driftEnvironment')}
                  class="sy-field sy-field-sm w-full"
                  data-testid="maint-driftEnvironment"
                  value={form().driftEnvironment}
                  onChange={(e) => set('driftEnvironment', e.currentTarget.value)}
                >
                  <option value="">Pick an environment…</option>
                  <For each={envs()} keyed={(e) => e.id}>
                    {(e) => (
                      <option value={e().name} selected={form().driftEnvironment === e().name}>
                        {e().name}
                      </option>
                    )}
                  </For>
                </select>
              </Field>
            </div>
          </Show>

          <label class="inline-flex items-center gap-2 text-[var(--sy-text)]">
            <input
              type="checkbox"
              data-testid="maint-enabled"
              checked={form().enabled}
              onChange={(e) => set('enabled', e.currentTarget.checked)}
            />
            Runs on its schedule (off: only when you run it)
          </label>

          <Show when={serverError()}>
            {(e) => (
              <p class="m-0 fs-12 text-[var(--sy-red)] break-words" role="alert" data-testid="maint-server-error">
                {e()}
              </p>
            )}
          </Show>

          <div class="flex justify-end gap-2">
            <button type="button" class="sy-btn sy-btn-sm" onClick={() => props.onClose()}>
              Cancel
            </button>
            <button type="submit" class="sy-btn sy-btn-sm sy-btn-primary" data-testid="maint-save" disabled={saving()}>
              {editing() ? 'Save' : 'Add check'}
            </button>
          </div>
        </form>
      </Contained>
    </ModalDialog>
  );
}

export default ScheduleDialog;
