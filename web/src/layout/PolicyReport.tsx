import { For, Match, Show, Switch, createMemo, createSignal, onSettled } from 'solid-js';
import { useApp } from '../core/app-context';
import type { PolicyReport as PolicyReportModel } from '../core/models/syre.models';
import { displayId } from '../shared/DisplayId';

/** Plain names of the rules and directives a report row can be about. */
const RULE_LABELS: Record<string, string> = {
  role: 'Control-only role',
  allowed_work: 'Allowed work',
  quiet_hours: 'Quiet hours',
  max_sessions: 'Max sessions',
  max_loadavg: 'Max load average',
  reserve_cpu: 'CPU kept for you',
  min_free_ram: 'RAM kept free',
  'machine.pause_or_drain': 'Paused or draining',
  'machine.throttle': 'Throttle',
  hold: 'Holds',
};

export function ruleLabel(rule: string): string {
  return RULE_LABELS[rule] ?? rule;
}

function overrideText(row: {
  overrides_requested: number;
  overrides_approved: number;
  overrides_denied: number;
  overrides_used: number;
  followed: boolean;
}): string {
  if (!row.overrides_requested) return 'none';
  const parts = [`${row.overrides_requested} asked`];
  if (row.overrides_approved) parts.push(`${row.overrides_approved} approved`);
  if (row.overrides_denied) parts.push(`${row.overrides_denied} denied`);
  if (row.overrides_used) parts.push(`${row.overrides_used} used`);
  return parts.join(', ') + (row.followed ? '' : ' (before any block)');
}

/**
 * Settings → Policy report (SYR-ADQZX): over the last week, how often each machine rule
 * kept work off a machine, and whether the Orchestrator broke the glass (asked for an
 * override), with what came of it.
 */
export function PolicyReport() {
  const app = useApp();

  const [report, setReport] = createSignal<PolicyReportModel | null>(null);
  const [error, setError] = createSignal('');

  const rows = createMemo(() => report()?.rows ?? []);
  const overrides = createMemo(() => report()?.overrides ?? []);

  const summary = createMemo(() => {
    const t = report()?.totals;
    if (!t) return '';
    if (!t.Blocks && !t.Requested) {
      return 'No rule kept work off a machine, and no override was requested.';
    }
    const blocks = `${t.Blocks} piece${t.Blocks === 1 ? '' : 's'} of work held back by machine rules`;
    if (!t.Requested) return `${blocks}; no override was requested.`;
    return `${blocks}; ${t.Requested} override${t.Requested === 1 ? '' : 's'} requested: ${t.Approved} approved, ${t.Denied} denied, ${t.Used} used.`;
  });

  onSettled(() => {
    let active = true;
    void app.api
      .getPolicyReport(7)
      .then((res) => {
        if (active) setReport(res);
      })
      .catch((err) => {
        if (active) {
          setError(err instanceof Error ? err.message : 'Could not load the policy report');
        }
      });
    return () => {
      active = false;
    };
  });

  return (
    <section
      class="rounded-[var(--sy-radius-lg)] bg-[var(--sy-surface-card)] p-4 space-y-3 fs-12"
      data-testid="policy-report"
      aria-labelledby="sy-policy-report-title"
    >
      <div
        id="sy-policy-report-title"
        class="fs-11 font-semibold uppercase tracking-wider text-[var(--sy-text-muted)]"
      >
        Policy report · last 7 days
      </div>

      <Switch>
        <Match when={error()}>
          {(err) => (
            <p class="m-0 fs-11.5 text-[#f0a3a3]" role="alert">
              {err()}
            </p>
          )}
        </Match>
        <Match when={report()}>
          <p class="m-0 fs-11.5 text-[var(--sy-text-secondary)]" data-testid="policy-report-summary">
            {summary()}
          </p>

          <Show when={rows().length > 0}>
            <table class="w-full text-left fs-11.5" data-testid="policy-report-rows">
              <thead class="fs-10.5 uppercase tracking-wider text-[var(--sy-text-muted)]">
                <tr>
                  <th class="py-1 font-medium">Machine</th>
                  <th class="py-1 font-medium">Rule</th>
                  <th class="py-1 font-medium text-right">Blocked</th>
                  <th class="py-1 font-medium">Overrides</th>
                </tr>
              </thead>
              <tbody>
                <For each={rows()} keyed={(row) => row.worker_id}>
                  {(row) => (
                    <tr class="border-t border-white/5 align-top">
                      <td class="py-1.5 pr-2 text-[var(--sy-text)]">
                        {row().worker_name || row().worker_id}
                      </td>
                      <td
                        class="py-1.5 pr-2 text-[var(--sy-text)]"
                        title={row().last_message || undefined}
                      >
                        {ruleLabel(row().rule)}
                      </td>
                      <td class="py-1.5 pr-2 text-right font-mono-ide text-[var(--sy-text)]">
                        {row().blocks}
                      </td>
                      <td class="py-1.5 text-[var(--sy-text-secondary)]">{overrideText(row())}</td>
                    </tr>
                  )}
                </For>
              </tbody>
            </table>
          </Show>

          <Show when={overrides().length > 0}>
            <details
              class="rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-card)]"
              data-testid="policy-report-overrides"
            >
              <summary class="cursor-pointer list-none px-3 py-2 fs-11.5 text-[var(--sy-text-secondary)]">
                Override requests ({overrides().length})
              </summary>
              <ul class="m-0 list-none space-y-1.5 px-3 pb-3">
                <For each={overrides()} keyed={(o) => o.id}>
                  {(o) => (
                    <li class="fs-11.5 text-[var(--sy-text)]">
                      <span class="font-mono-ide text-[var(--sy-text-muted)]">
                        {displayId(o().sid)}
                      </span>{' '}
                      {o().status}
                      {o().use_count ? `, used ${o().use_count}×` : ''}:{' '}
                      <span class="text-[var(--sy-text-secondary)]">{o().reason}</span>
                    </li>
                  )}
                </For>
              </ul>
            </details>
          </Show>
        </Match>
        <Match when={true}>
          <p class="m-0 fs-11.5 text-[var(--sy-text-muted)]">Loading…</p>
        </Match>
      </Switch>
    </section>
  );
}

export default PolicyReport;
