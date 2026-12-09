import { For, Show, createEffect, createMemo, createSignal } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { Issue } from '../../core/models/syre.models';
import { parseSid, routeSid } from '../../core/routing/sid-links';
import { displayId } from '../../shared/DisplayId';
import { IssueId } from '../../shared/IssueId';
import { ToneChip } from '../../shared/ToneChip';
import { safeHttpUrl } from '../../shared/safe-url';
import { StepChips } from '../runbook/RunbookParts';
import { type MaintenanceResult, type ScheduleView, verdictLabel, verdictTone } from './maintenance.models';
import { ScheduleDialog } from './ScheduleDialog';
import { absoluteTime, timeAgo } from '../../shared/duration';

/** Where a schedule's issue opens in Plan, and the issue when the app holds it. */
export function scheduleIssueLink(
  s: Pick<ScheduleView, 'issue_id' | 'issue_ref'>,
  issues: readonly Issue[],
): { href: string; issue?: Issue } | null {
  if (!s.issue_id && !s.issue_ref) return null;
  const issue = s.issue_id ? issues.find((i) => i.id === s.issue_id) : undefined;
  if (issue) return { href: `/plan/${issue.sid}`, issue };
  const sid = routeSid(s.issue_ref ?? '');
  return { href: parseSid(sid)?.prefix === 'i' ? `/plan/${sid}` : '/plan' };
}

/** In the future: "in 5 min", "in 3 h"; past: as `ago`. */
function until(iso: string, now: number): string {
  const ms = Date.parse(iso) - now;
  if (!Number.isFinite(ms)) return '';
  if (ms <= 60_000) return 'now';
  const min = Math.round(ms / 60_000);
  if (min < 60) return `in ${min} min`;
  const h = Math.round(min / 60);
  return h < 48 ? `in ${h} h` : `in ${Math.round(h / 24)} days`;
}

function ResultRow(props: { result: MaintenanceResult; now: number }) {
  const at = createMemo(() => props.result.observed_at ?? props.result.created_at);
  return (
    <li class="flex flex-col gap-1 py-1 border-b border-[var(--sy-hairline)] min-w-0" data-testid="maint-result" data-verdict={props.result.verdict ?? ''}>
      <div class="flex flex-wrap items-center gap-2 fs-11.5">
        <time class="text-[var(--sy-text-muted)] min-w-[5.5rem]" datetime={at()} title={absoluteTime(at())}>
          {timeAgo(at(), props.now)}
        </time>
        <Show when={props.result.state === 'pending'} fallback={<ToneChip tone={verdictTone(props.result.verdict)}>{verdictLabel(props.result.verdict)}</ToneChip>}>
          <ToneChip tone="active">measuring</ToneChip>
        </Show>
        <span class="text-[var(--sy-text-secondary)] break-words min-w-0">{props.result.summary || props.result.error}</span>
      </div>
      <Show when={props.result.measure?.drift?.steps?.length}>
        <StepChips steps={props.result.measure?.drift?.steps ?? []} label="Steps checked again" />
      </Show>
    </li>
  );
}

/** One schedule: its verdict and summary, when it ran and runs next, its trip and issue, and actions. */
function ScheduleRow(props: {
  schedule: ScheduleView;
  mode: 'ship' | 'settings';
  now: number;
  selected: boolean;
  onEdit: (s: ScheduleView) => void;
}) {
  const app = useApp();
  const [open, setOpen] = createSignal(false);
  const busy = createMemo(() => !!app.maintenance.busy()[props.schedule.id]);
  /** What the person just set, shown until the hub answers. */
  const [enabling, setEnabling] = createSignal<boolean | null>(null);
  const enabled = createMemo(() => enabling() ?? props.schedule.enabled);

  async function setEnabled(value: boolean): Promise<void> {
    setEnabling(value);
    await app.maintenance.setEnabled(props.schedule, value);
    setEnabling(null);
  }
  const results = createMemo(() => app.maintenance.results(props.schedule.id));
  const link = createMemo(() => scheduleIssueLink(props.schedule, app.issues.issues()));

  function toggle(): void {
    const next = !open();
    setOpen(next);
    if (next) void app.maintenance.loadResults(props.schedule.id);
  }

  async function remove(): Promise<void> {
    const ok = await app.confirmDialog.confirm({
      title: 'Delete this check?',
      message: `Delete ${props.schedule.what} and its results? Its issue, if any, stays.`,
      confirmLabel: 'Delete check',
      danger: true,
    });
    if (ok) void app.maintenance.delete(props.schedule);
  }

  return (
    <li
      class={[
        'flex flex-col gap-1.5 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)] px-3 py-2 fs-12.5 min-w-0',
        { 'shadow-[inset_0_0_0_1px_var(--sy-accent-tab)]': props.selected },
      ]}
      data-testid="maint-schedule"
      data-schedule={props.schedule.sid}
      data-kind={props.schedule.kind}
      data-verdict={props.schedule.verdict ?? ''}
    >
      <div class="flex flex-wrap items-center gap-x-2 gap-y-1">
        <ToneChip tone={verdictTone(props.schedule.verdict)} testId="maint-verdict">
          {verdictLabel(props.schedule.verdict)}
        </ToneChip>
        <span class="font-semibold text-[var(--sy-text)] break-words">{props.schedule.what}</span>
        <span class="font-mono-ide fs-11 text-[var(--sy-text-muted)]">{displayId(props.schedule.sid)}</span>
        <Show when={!props.schedule.enabled}>
          <span class="fs-11 text-[var(--sy-text-muted)]">off</span>
        </Show>
      </div>
      <Show when={props.schedule.summary}>
        {(s) => (
          <p class="m-0 fs-12 text-[var(--sy-text-secondary)] break-words" data-testid="maint-summary">
            {s()}
          </p>
        )}
      </Show>
      <div class="flex flex-wrap items-center gap-x-3 gap-y-1 fs-11.5 text-[var(--sy-text-muted)]">
        <span>
          every <span class="font-mono-ide">{props.schedule.interval}</span>
        </span>
        <Show when={props.schedule.last_run_at}>
          {(t) => (
            <span>
              ran{' '}
              <time datetime={t()} title={absoluteTime(t())}>
                {timeAgo(t(), props.now)}
              </time>
            </span>
          )}
        </Show>
        <Show when={props.schedule.enabled}>
          <span>
            next{' '}
            <time datetime={props.schedule.next_due} title={absoluteTime(props.schedule.next_due)}>
              {until(props.schedule.next_due, props.now)}
            </time>
          </span>
        </Show>
        <Show when={props.schedule.tripped_at}>
          {(t) => (
            <span class={props.schedule.level === 'fail' ? 'text-[var(--sy-red)]' : 'text-[var(--sy-amber)]'} data-testid="maint-tripped">
              {props.schedule.level === 'fail' ? 'failing' : 'warning'} since{' '}
              <time datetime={t()} title={absoluteTime(t())}>
                {timeAgo(t(), props.now)}
              </time>{' '}
              ×{props.schedule.count}
            </span>
          )}
        </Show>
        <Show when={link()}>
          {(l) => (
            <a class="sy-focusable inline-flex items-center gap-1 text-[var(--sy-text)] hover:underline" href={safeHttpUrl(l().href)} data-testid="maint-issue">
              Issue{' '}
              <Show when={l().issue} fallback={<IssueId label={props.schedule.issue_ref} />}>
                {(iss) => <IssueId issue={iss()} />}
              </Show>
            </a>
          )}
        </Show>
        <Show when={props.schedule.decision === 'capped'}>
          <span class="text-[var(--sy-amber)]">Not filed: the project is at its cap of open maintenance issues</span>
        </Show>
      </div>
      <div class="flex flex-wrap items-center gap-1.5">
        <Show when={props.schedule.decision === 'capped'}>
          <button
            type="button"
            class="sy-btn sy-btn-sm sy-btn-soft"
            data-testid="maint-file"
            disabled={busy()}
            aria-label={`File an issue for ${props.schedule.what}`}
            onClick={() => void app.maintenance.fileIssue(props.schedule)}
          >
            File issue
          </button>
        </Show>
        <button
          type="button"
          class="sy-btn sy-btn-sm"
          data-testid="maint-run"
          disabled={busy()}
          aria-label={`Run ${props.schedule.what} now`}
          onClick={() => void app.maintenance.runNow(props.schedule)}
        >
          Run now
        </button>
        <Show when={props.mode === 'ship'}>
          <button
            type="button"
            class="sy-btn sy-btn-sm"
            data-testid="maint-results-toggle"
            aria-expanded={open() ? 'true' : 'false'}
            onClick={toggle}
          >
            Results
          </button>
        </Show>
        <label class="inline-flex items-center gap-1.5 fs-11.5 text-[var(--sy-text-secondary)]">
          <input
            type="checkbox"
            role="switch"
            data-testid="maint-enabled-toggle"
            checked={enabled()}
            disabled={busy()}
            aria-label={`Run ${props.schedule.what} on its schedule`}
            onChange={(e) => void setEnabled(e.currentTarget.checked)}
          />
          On schedule
        </label>
        <span class="flex-1" />
        <button type="button" class="sy-btn sy-btn-sm" data-testid="maint-edit" onClick={() => props.onEdit(props.schedule)}>
          Edit
        </button>
        <button type="button" class="sy-btn sy-btn-sm text-[var(--sy-red)]" data-testid="maint-delete" disabled={busy()} onClick={() => void remove()}>
          Delete
        </button>
      </div>
      <Show when={open()}>
        <ul class="m-0 p-0 list-none" aria-label={`Recent results of ${props.schedule.what}`} data-testid="maint-results">
          <Show when={results()} fallback={<li class="fs-11.5 text-[var(--sy-text-muted)]">Loading…</li>}>
            <For each={results() ?? []} keyed={(r) => r.id} fallback={<li class="fs-11.5 text-[var(--sy-text-muted)]">No results yet: it runs at the next tick.</li>}>
              {(r) => <ResultRow result={r()} now={props.now} />}
            </For>
          </Show>
        </ul>
      </Show>
    </li>
  );
}

/**
 * A project's maintenance checks (docs/design/maintenance.md): in Ship, each schedule's
 * verdict, summary and recent results with Run now and File issue; in Settings, the same
 * list for making, changing and deleting them.
 */
export function MaintenanceList(props: { projectId: string; mode: 'ship' | 'settings'; now: number; selectedSid?: string }) {
  const app = useApp();
  const [editing, setEditing] = createSignal<ScheduleView | null>(null);
  const [creating, setCreating] = createSignal(false);
  const schedules = createMemo(() => app.maintenance.schedulesFor(props.projectId));
  const tripped = createMemo(() => schedules().filter((s) => s.verdict === 'warn' || s.verdict === 'fail').length);

  // The id through a memo: in settings every rerun loads, and the project is replaced on
  // every fleet update.
  const projectId = createMemo(() => props.projectId);
  createEffect(
    () => ({ id: projectId(), load: props.mode === 'settings' || !app.maintenance.loaded(projectId()) }),
    ({ id, load }) => {
      if (id && load) void app.maintenance.loadProject(id);
    },
  );

  return (
    <Show when={props.mode === 'settings' || schedules().length > 0}>
      <div class="flex flex-col gap-1.5 min-w-0" data-testid={props.mode === 'ship' ? 'ship-maintenance' : 'settings-maintenance-list'}>
        <div class="flex items-center gap-2">
          <h3 class="sy-ship-h3 m-0 fs-11.5 font-semibold uppercase tracking-[0.05em] text-[var(--sy-text-secondary)]">
            Maintenance · {schedules().length}
            <Show when={tripped() > 0}>
              <span class="text-[var(--sy-amber)]"> · {tripped()} tripped</span>
            </Show>
          </h3>
          <span class="flex-1" />
          <button type="button" class="sy-btn sy-btn-sm sy-btn-soft" data-testid="maint-new" onClick={() => setCreating(true)}>
            New check
          </button>
        </div>
        <Show when={app.maintenance.error()}>
          {(err) => (
            <p class="m-0 fs-12 text-[var(--sy-red)]" role="alert" data-testid="maint-error">
              {err()}
            </p>
          )}
        </Show>
        <ul class="m-0 p-0 list-none flex flex-col gap-1.5" data-testid="maint-schedules">
          <For
            each={schedules()}
            keyed={(s) => s.id}
            fallback={<li class="fs-12 text-[var(--sy-text-muted)]">No checks yet. A check runs on the hub or a machine and files an issue when it trips.</li>}
          >
            {(s) => (
              <ScheduleRow
                schedule={s()}
                mode={props.mode}
                now={props.now}
                selected={props.selectedSid === s().sid}
                onEdit={(x) => setEditing(x)}
              />
            )}
          </For>
        </ul>
        <Show when={creating()}>
          <ScheduleDialog projectId={props.projectId} onClose={() => setCreating(false)} />
        </Show>
        <Show when={editing()}>
          {(s) => <ScheduleDialog projectId={props.projectId} schedule={s()} onClose={() => setEditing(null)} />}
        </Show>
      </div>
    </Show>
  );
}
