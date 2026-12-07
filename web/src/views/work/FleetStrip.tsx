import { For, Show, createMemo } from 'solid-js';
import { useApp } from '../../core/app-context';
import { countWorkerSlots, machineLoadLabel } from '../../core/state/work-logic';
import { FooterUsage } from '../../layout/FooterUsage';
import { LoadAvatar } from '../../shared/ActivitySpinner';
import { CapacityBar, formatGB } from '../../shared/CapacityBar';
import { ENTER_POP, createFlip } from '../../shared/motion/motion';
import { ShareDial } from '../../shared/ShareDial';
import { loadTextColor, spinnerMachine } from '../../shared/spinner-logic';
import { Tooltip } from '../../shared/Tooltip';

/**
 * The status bar along the bottom of every mode: connection dot, unified fleet capacity
 * readout, per-machine load + inline Syre Share / Boost control, and provider usage.
 */
export function FleetStrip() {
  const app = useApp();

  const fleetCap = createMemo(() => app.fleet.fleetCapacity());

  /** Green when the hub is connected and a machine is online. */
  const connection = createMemo(() => {
    const s = app.socket.state();
    if (s !== 'connected') {
      return {
        ok: false,
        label: s === 'connecting' ? 'Connecting to the hub…' : 'Not connected to the hub',
      };
    }
    const n = app.ui.onlineCount();
    if (n === 0) return { ok: false, label: 'Connected to the hub; no machine online' };
    return {
      ok: true,
      label: `Connected to the hub; ${n} machine${n === 1 ? '' : 's'} online`,
    };
  });

  const machines = createMemo(() => {
    const running = countWorkerSlots(app.fleet.tasks(), app.work.items());
    const load = app.fleet.loadByWorker();
    return app.fleet.workers().map((w) => {
      const h = load[w.id];
      return {
        id: w.id,
        sid: w.sid,
        worker: w,
        ...machineLoadLabel(w, running.get(w.id) ?? 0),
        machine: spinnerMachine(w.name, h),
        loadPct: h ? Math.round(h.score * 100) : null,
        loadColor: loadTextColor(h ? h.score : null),
      };
    });
  });

  const fleetLoad = createMemo(() => fleetCap().load);
  const fleetMachine = createMemo(() => spinnerMachine('Fleet', fleetLoad()));
  const fleetLoadPct = createMemo(() => {
    const fl = fleetLoad();
    return fl ? Math.round(fl.score * 100) : null;
  });
  const fleetLoadColor = createMemo(() => loadTextColor(fleetLoad()?.score ?? null));

  const capacityTooltip = createMemo(() => {
    const cap = fleetCap();
    if (cap.bottleneck !== 'none' && cap.bottleneck_summary) {
      return `Fleet constrained: ${cap.bottleneck_summary}`;
    }
    return `Fleet pool: ${formatGB(cap.ram_allocatable_free_mb)} / ${formatGB(cap.ram_total_mb)} free`;
  });

  const capacityTone = createMemo<'normal' | 'warn' | 'danger'>(() => {
    const b = fleetCap().bottleneck;
    if (b === 'ram' || b === 'cooldown') return 'danger';
    return b !== 'none' ? 'warn' : 'normal';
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
            class="inline-flex items-center justify-center w-3 h-4"
            role="img"
            aria-label={connection().label}
            data-testid="connection-dot"
          >
            <span
              class={[
                'h-2 w-2 rounded-full',
                {
                  'bg-[var(--sy-green)]': connection().ok,
                  'bg-[var(--sy-text-muted)]': !connection().ok,
                },
              ]}
            />
          </span>
        </Tooltip>

        <Show
          when={machines().length > 0}
          fallback={<span class="text-[var(--sy-text-muted)]">No machines yet</span>}
        >
          <Tooltip text={capacityTooltip()}>
            <a
              href="/fleet"
              class="inline-flex items-center gap-1.5 no-underline hover:underline text-[var(--sy-text)]"
              data-testid="footer-fleet-capacity"
            >
              <span aria-hidden="true" class="inline-flex">
                <LoadAvatar machine={fleetMachine()} size={14} />
              </span>
              <span class="font-mono-ide fs-11.5">
                Fleet {fleetCap().active_sessions} active
              </span>
              <Show when={fleetLoadPct() !== null}>
                <span class="font-mono-ide fs-11" style={{ color: fleetLoadColor() }}>
                  {fleetLoadPct()}%<span class="sy-sr-only"> load</span>
                </span>
              </Show>
              <Show when={fleetCap().ram_total_mb > 0}>
                <CapacityBar
                  class="w-[64px]"
                  compact={true}
                  totalMB={fleetCap().ram_total_mb}
                  usedMB={fleetCap().ram_used_mb}
                  syreMB={fleetCap().ram_syre_mb}
                  reservedMB={fleetCap().ram_reserved_mb}
                  freeMB={fleetCap().ram_allocatable_free_mb}
                  tone={capacityTone()}
                />
              </Show>
            </a>
          </Tooltip>

          <For each={machines()} keyed={(m) => m.worker.id}>
            {(m) => (
              <span class="inline-flex items-center gap-1.5" data-flip-id={m().worker.id}>
                <Tooltip text={m().reason}>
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
                <Show when={m().worker.status === 'online'}>
                  <ShareDial worker={m().worker} dropUp={true} />
                </Show>
              </span>
            )}
          </For>
        </Show>

        <span class="flex-1" />
        <FooterUsage />
      </footer>
    </div>
  );
}

export default FleetStrip;
