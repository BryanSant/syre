import { Show, createMemo } from 'solid-js';
import { useApp } from '../../core/app-context';
import { LoadAvatar } from '../../shared/ActivitySpinner';
import { MachineMeters } from '../../shared/MachineMeters';
import { loadTextColor, spinnerMachine } from '../../shared/spinner-logic';
import { Tooltip } from '../../shared/Tooltip';

/**
 * The fleet's meters, pinned as the Work Pipeline panel's last section (outside its scroll):
 * the whole fleet added up, as in the Fleet header, with a card per resource on hover or tap.
 */
export function PipelineFleetMeters() {
  const app = useApp();
  const fleetCap = createMemo(() => app.fleet.fleetCapacity());
  const fleetLoad = createMemo(() => fleetCap().load);
  const fleetMachine = createMemo(() => spinnerMachine('Fleet', fleetLoad()));
  const fleetLoadPct = createMemo(() => {
    const fl = fleetLoad();
    return fl ? Math.round(fl.score * 100) : null;
  });
  const fleetLoadColor = createMemo(() => loadTextColor(fleetLoad()?.score ?? null));
  const activeTasks = createMemo(() => fleetCap().active_sessions);
  const bottleneckTip = createMemo(() => {
    const cap = fleetCap();
    return cap.bottleneck !== 'none' && cap.bottleneck_summary
      ? `Fleet constrained: ${cap.bottleneck_summary}`
      : '';
  });

  return (
    <Show when={app.fleet.fleetMeters()}>
      {(mm) => (
        <section
          class="shrink-0 border-t border-[var(--sy-hairline)] px-3 pt-1.5 pb-2.5"
          aria-label="Fleet capacity"
          data-testid="pipeline-fleet-meters"
        >
          <div class="sy-pipeline-band-hdr px-0 justify-between">
            <Tooltip text={bottleneckTip()}>
              <a
                href="/fleet"
                class="inline-flex items-center gap-1.5 no-underline hover:underline"
                data-testid="pipeline-fleet-link"
              >
                <span aria-hidden="true" class="inline-flex">
                  <LoadAvatar machine={fleetMachine()} size={12} />
                </span>
                <span class="sy-pipeline-band-title">Fleet</span>
                <Show when={fleetLoadPct() !== null}>
                  <span
                    class="font-mono-ide fs-11"
                    style={{ color: fleetLoadColor() }}
                    data-testid="pipeline-fleet-load"
                  >
                    {fleetLoadPct()}%<span class="sy-sr-only"> load</span>
                  </span>
                </Show>
              </a>
            </Tooltip>
            <Show when={activeTasks() > 0}>
              <span
                class="ml-auto fs-11 text-[var(--sy-text-muted)] font-mono-ide shrink-0"
                data-testid="pipeline-fleet-tasks"
              >
                {activeTasks()} {activeTasks() === 1 ? 'Task' : 'Tasks'}
              </span>
            </Show>
          </div>
          <MachineMeters variant="compact" meters={mm()} cardPlacement="top-start" testId="queue-meters" />
        </section>
      )}
    </Show>
  );
}
