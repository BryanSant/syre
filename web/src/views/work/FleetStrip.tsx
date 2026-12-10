import { For, Show, createMemo } from 'solid-js';
import { useApp } from '../../core/app-context';
import { type WorkItem, countWorkerSlots, machineLoadLabel } from '../../core/state/work-logic';
import { FooterUsage } from '../../layout/FooterUsage';
import { LoadAvatar } from '../../shared/ActivitySpinner';
import { Contained } from '../../shared/Contained';
import { Icon } from '../../shared/Icon';
import { metersSummary } from '../../shared/machine-meters';
import { MachineMeters } from '../../shared/MachineMeters';
import { ENTER_POP, createFlip } from '../../shared/motion/motion';
import { shareDetailText } from '../../shared/share-logic';
import { loadTextColor, spinnerMachine } from '../../shared/spinner-logic';
import { Tooltip } from '../../shared/Tooltip';

const MAX_TOOLTIP_JOBS = 5;

/**
 * The status bar along the bottom of every mode: connection mark, per-machine load with
 * rich hover tooltip (share, meters, active jobs), and provider usage.
 */
export function FleetStrip() {
  const app = useApp();

  /**
   * The connection to the hub: a joined link when the socket is up (dim while no machine
   * is online), a broken one in amber when it is not.
   */
  const connection = createMemo(() => {
    const s = app.socket.state();
    if (s !== 'connected') {
      return {
        linked: false,
        tone: 'text-[var(--sy-amber)]',
        label: s === 'connecting' ? 'Connecting to the hub…' : 'Not connected to the hub',
      };
    }
    const n = app.ui.onlineCount();
    if (n === 0) {
      return {
        linked: true,
        tone: 'text-[var(--sy-text-muted)]',
        label: 'Connected to the hub; no machine online',
      };
    }
    return {
      linked: true,
      tone: 'text-[var(--sy-text-secondary)]',
      label: `Connected to the hub; ${n} machine${n === 1 ? '' : 's'} online`,
    };
  });

  const activeJobsByWorker = createMemo(() => {
    const map = new Map<string, WorkItem[]>();
    for (const item of app.work.items()) {
      if (!item.occupiesSlot || !item.workerId) continue;
      const list = map.get(item.workerId);
      if (list) list.push(item);
      else map.set(item.workerId, [item]);
    }
    return map;
  });

  const machines = createMemo(() => {
    const running = countWorkerSlots(app.fleet.tasks(), app.work.items());
    const load = app.fleet.loadByWorker();
    const jobsByWorker = activeJobsByWorker();
    return app.fleet.workers().map((w) => {
      const h = load[w.id];
      const jobs = jobsByWorker.get(w.id) ?? [];
      const shareText =
        w.status === 'online' ? shareDetailText(w.share, w.policy?.share_pct) : '';
      return {
        id: w.id,
        sid: w.sid,
        worker: w,
        ...machineLoadLabel(w, running.get(w.id) ?? 0),
        machine: spinnerMachine(w.name, h),
        loadPct: h ? Math.round(h.score * 100) : null,
        loadColor: loadTextColor(h ? h.score : null),
        shareText,
        jobs,
      };
    });
  });

  let footerEl: HTMLElement | undefined;
  createFlip({
    host: () => footerEl,
    keys: () => machines().map((m) => m.worker.id),
    enter: ENTER_POP,
  });

  return (
    <div class="hidden md:block shrink-0">
      <footer
        ref={(el) => {
          footerEl = el;
        }}
        class="relative flex flex-wrap items-center gap-x-4 gap-y-1 px-4 py-1 fs-12 text-[var(--sy-text-secondary)] bg-[var(--sy-bg-chrome)] border-t border-[var(--sy-hairline)]"
        aria-label="Fleet and quota"
        data-testid="fleet-strip"
      >
        <Tooltip text={connection().label}>
          <span
            class={['inline-flex items-center justify-center w-4 h-4', connection().tone]}
            role="img"
            aria-label={connection().label}
            data-testid="connection-mark"
            data-linked={connection().linked ? 'true' : 'false'}
          >
            <Icon name={connection().linked ? 'connected' : 'disconnected'} size={14} />
          </span>
        </Tooltip>

        <Show
          when={machines().length > 0}
          fallback={<span class="text-[var(--sy-text-muted)]">No machines yet</span>}
        >
          <For each={machines()} keyed={(m) => m.worker.id}>
            {(m) => {
              const ariaSummary = () => {
                const cur = m();
                const parts: string[] = [cur.worker.name];
                if (cur.shareText) parts.push(cur.shareText);
                else if (cur.note) parts.push(cur.note);
                if (cur.reason) parts.push(cur.reason);
                const meters = cur.worker.status === 'online' ? metersSummary(cur.worker.meters) : '';
                if (meters) parts.push(meters);
                if (cur.jobs.length > 0) {
                  parts.push(`${cur.jobs.length} active job${cur.jobs.length === 1 ? '' : 's'}`);
                }
                return parts.join(' · ');
              };
              return (
                <span class="inline-flex items-center gap-1.5" data-flip-id={m().worker.id}>
                  <Tooltip
                    title={m().worker.name}
                    ariaText={ariaSummary()}
                    content={() => {
                      const visibleJobs = () => m().jobs.slice(0, MAX_TOOLTIP_JOBS);
                      const extraJobs = () => Math.max(0, m().jobs.length - MAX_TOOLTIP_JOBS);
                      return (
                        <div
                          class="flex flex-col gap-1.5 min-w-[210px] max-w-[300px]"
                          data-testid="footer-machine-tooltip"
                        >
                          <Show when={m().shareText || m().note}>
                            <div class="fs-11 text-[var(--sy-text-secondary)]">
                              {m().shareText || m().note}
                            </div>
                          </Show>
                          <Show when={m().reason}>
                            {(reason) => (
                              <div class="fs-11 text-[var(--sy-amber)]">{reason()}</div>
                            )}
                          </Show>
                          <Show when={m().worker.status === 'online' && m().worker.meters}>
                            <MachineMeters
                              meters={m().worker.meters}
                              variant="compact"
                              interactive={false}
                            />
                          </Show>
                          <div class="border-t border-[color-mix(in_srgb,var(--sy-tip-fg)_16%,transparent)] pt-1.5 flex flex-col gap-1">
                            <Show
                              when={m().jobs.length > 0}
                              fallback={
                                <span class="fs-11 text-[var(--sy-text-muted)]">
                                  No active jobs
                                </span>
                              }
                            >
                              <span class="fs-10.5 font-semibold uppercase tracking-[0.04em] text-[var(--sy-text-muted)]">
                                Active jobs ({m().jobs.length})
                              </span>
                              <ul class="m-0 p-0 list-none flex flex-col gap-0.5">
                                <For each={visibleJobs()} keyed={(job) => job.id}>
                                  {(job) => (
                                    <li class="flex items-center gap-1.5 fs-11 min-w-0">
                                      <Icon name={job().agent} size={11} class="shrink-0" />
                                      <span class="truncate">{job().title}</span>
                                    </li>
                                  )}
                                </For>
                              </ul>
                              <Show when={extraJobs() > 0}>
                                <span class="fs-10.5 text-[var(--sy-text-muted)]">
                                  +{extraJobs()} more
                                </span>
                              </Show>
                            </Show>
                          </div>
                        </div>
                      );
                    }}
                  >
                    <a
                      href={`/fleet/${encodeURIComponent(m().sid)}`}
                      class={[
                        'inline-flex items-center gap-1.5 no-underline hover:underline',
                        {
                          'text-[var(--sy-amber)]': m().tone === 'warn',
                          'text-[var(--sy-text-muted)]': m().tone === 'stale',
                          'text-[var(--sy-text-secondary)]': m().tone === 'muted',
                        },
                      ]}
                      data-testid="footer-machine"
                    >
                      <span aria-hidden="true" class="inline-flex">
                        <LoadAvatar machine={m().machine} size={14} />
                      </span>
                      {m().text}
                      <Show when={m().loadPct !== null}>
                        <span class="font-mono-ide fs-11" style={{ color: m().loadColor }}>
                          {m().loadPct}%<span class="sy-sr-only"> load</span>
                        </span>
                      </Show>
                    </a>
                  </Tooltip>
                </span>
              );
            }}
          </For>
        </Show>

        <span class="flex-1" />
        <Contained name="Usage" inline>
          <FooterUsage />
        </Contained>
      </footer>
    </div>
  );
}

export default FleetStrip;
