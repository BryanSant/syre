import { For, createMemo } from 'solid-js';
import {
  accountHealth,
  bindingWindow,
  formatResetTime,
  usedPercent,
} from '../../core/models/agent-usage';
import { loadLevelOf } from '../../core/state/activity-logic';
import { countWorkerSlots, machineLoadLabel } from '../../core/state/work-logic';
import { useApp } from '../../core/app-context';
import { LoadAvatar } from '../../shared/ActivitySpinner';
import { Icon } from '../../shared/Icon';
import { loadTextColor, spinnerMachine } from '../../shared/spinner-logic';

/** Read-only fleet and quota summary for a phone. */
export function MobileFleet() {
  const app = useApp();

  const machines = createMemo(() => {
    const running = countWorkerSlots(app.fleet.tasks(), app.work.items());
    const load = app.fleet.loadByWorker();
    return app.fleet.workers().map((w) => {
      const label = machineLoadLabel(w, running.get(w.id) ?? 0);
      const h = load[w.id];
      return {
        id: w.id,
        name: w.name,
        machine: spinnerMachine(w.name, h, w.os),
        loadWord: h
          ? `${loadLevelOf(h.score)} ${Math.round(h.score * 100)}%`
          : w.status === 'online'
            ? ''
            : 'offline',
        loadColor: loadTextColor(h ? h.score : null),
        tone: label.tone,
        note: label.note || 'idle',
      };
    });
  });

  const quotas = createMemo(() =>
    app.agentAccounts
      .accounts()
      .map((a) => {
        const key = a.id;
        if (accountHealth(a) === 'logged_out') {
          return { key, label: a.label || a.id, text: 'signed out', warn: true };
        }
        const pct = usedPercent(a);
        if (pct == null) return null;
        const w = bindingWindow(a.usage);
        const reset = pct >= 75 && w?.resets_at ? ` → ${formatResetTime(w.resets_at)}` : '';
        return { key, label: a.label || a.id, text: `${pct}%${reset}`, warn: pct >= 75 };
      })
      .filter((x): x is { key: string; label: string; text: string; warn: boolean } => !!x),
  );

  return (
    <div
      class="flex flex-col h-full min-h-0 overflow-y-auto bg-[var(--sy-bg-canvas)] text-[var(--sy-text)]"
      data-testid="mobile-fleet"
    >
      <div class="px-4 pt-4 pb-1">
        <a href="/inbox" class="sy-btn sy-btn-sm h-[44px] -ml-2 no-underline">
          <span class="inline-flex rotate-180">
            <Icon name="chevron-right" size={12} />
          </span>
          Inbox
        </a>
      </div>
      <h1 class="px-4 m-0 pb-2 fs-15 font-semibold">Fleet (read-only)</h1>
      <ul class="m-0 p-0 list-none">
        <For
          each={machines()}
          fallback={<li class="px-4 py-3 fs-13 text-[var(--sy-text-muted)]">No machines yet.</li>}
        >
          {(m) => (
            <li
              class="grid grid-cols-[28px_minmax(0,1fr)_auto_96px] items-center gap-2.5 px-4 py-2.5 border-b border-[var(--sy-hairline)] fs-14"
              data-machine={m.name}
            >
              <LoadAvatar machine={m.machine} size={28} osMark />
              <span class="truncate">{m.name}</span>
              <span class="fs-12.5" style={{ color: m.loadColor }}>
                {m.loadWord}
              </span>
              <span
                class={[
                  'text-right fs-12.5',
                  {
                    'text-[var(--sy-amber)]': m.tone === 'warn',
                    'text-[var(--sy-text-muted)]': m.tone !== 'warn',
                  },
                ]}
              >
                {m.note}
              </span>
            </li>
          )}
        </For>
      </ul>

      <h2 class="px-4 pt-4 mb-1 fs-12 font-semibold uppercase tracking-wider text-[var(--sy-text-secondary)]">
        Quota
      </h2>
      <ul class="m-0 p-0 list-none" data-testid="mobile-quota">
        <For
          each={quotas()}
          fallback={
            <li class="px-4 py-1.5 fs-13 text-[var(--sy-text-muted)]">No usage reported yet.</li>
          }
        >
          {(q) => (
            <li class="flex justify-between px-4 py-1.5 fs-14">
              <span>{q.label}</span>
              <span
                class={{
                  'text-[var(--sy-amber)]': q.warn,
                  'text-[var(--sy-text-secondary)]': !q.warn,
                }}
              >
                {q.text}
              </span>
            </li>
          )}
        </For>
      </ul>

      <p class="px-4 py-4 fs-12.5 leading-relaxed text-[var(--sy-text-muted)]">
        No board, wall or placement editing on a phone. Terminals only as an emergency take-control,
        behind a confirmation.
      </p>
    </div>
  );
}

export default MobileFleet;
