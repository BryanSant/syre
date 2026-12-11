import { Show, createMemo } from 'solid-js';
import { useApp } from '../../core/app-context';
import type { Worker } from '../../core/models/syre.models';
import { countWorkerSlots } from '../../core/state/work-logic';
import { LoadAvatar } from '../../shared/ActivitySpinner';
import { MachineMeters } from '../../shared/MachineMeters';
import { createFlip } from '../../shared/motion/motion';
import { PresenceList } from '../../shared/motion/PresenceList';
import { loadTextColor, spinnerMachine } from '../../shared/spinner-logic';
import { Tooltip } from '../../shared/Tooltip';
import {
  fleetMachineRows,
  formatMachineSubtitle,
  formatMachineTooltip,
  taskCountLabel,
} from './pipeline-logic';
import './PipelineRail.css';

const flipIdOf = (w: Worker) => `fleet-machine:${w.id}`;

/**
 * One machine of the Fleet section, a link to the Fleet view: its load avatar with the OS
 * mark, its name over one line of status, and how many tasks run on it.
 */
function FleetMachineRow(props: { worker: Worker; slots: number }) {
  const app = useApp();
  const load = () => (props.worker.status === 'online' ? app.fleet.loadByWorker()[props.worker.id] : undefined);
  // The machine's load ticks every few seconds; the avatar, tooltip and status line change only when what they show does.
  const machine = createMemo(() => spinnerMachine(props.worker.name, load(), props.worker.os), {
    equals: (a, b) => a.name === b.name && a.load === b.load && a.cause === b.cause && a.os === b.os,
  });
  const tip = createMemo(() => formatMachineTooltip(props.worker, load(), props.slots), {
    equals: (a, b) => a.title === b.title && a.body === b.body,
  });
  const sub = createMemo(() => formatMachineSubtitle(props.worker, load()), {
    equals: (a, b) => a.text === b.text && a.color === b.color,
  });
  return (
    <Tooltip title={tip().title} text={tip().body} triggerClass="block min-w-0">
      <a
        href="/fleet"
        class="sy-focusable sy-pipeline-fleet-machine"
        data-machine={props.worker.name}
        data-testid="pipeline-fleet-machine"
      >
        <LoadAvatar
          machine={machine()}
          size={30}
          shape="round"
          osMark={true}
          fallbackIcon="monitor"
          tooltip={false}
        />
        <span class="flex-1 min-w-0 flex flex-col">
          <span class="block truncate fs-12.5 font-semibold text-[var(--sy-text)]">{props.worker.name}</span>
          <span
            class="block truncate fs-11.5"
            style={{ color: sub().color }}
            data-testid="pipeline-fleet-machine-status"
          >
            {sub().text}
          </span>
        </span>
        <Show when={props.slots > 0}>
          <span
            class="font-mono-ide fs-11 text-[var(--sy-text-muted)] shrink-0"
            data-testid="pipeline-fleet-machine-tasks"
          >
            {props.slots}
            <span class="sy-sr-only"> running</span>
          </span>
        </Show>
      </a>
    </Tooltip>
  );
}

/**
 * The Work Pipeline panel's last section, pinned under the projects (outside their scroll):
 * the fleet's load and running tasks in one "Total Load" row, the fleet's meters (every
 * online machine added up, as in the Fleet header), then the machines to look at
 * first (online, most loaded: `fleetMachineRows`), each a link to the Fleet view, and
 * "N more" for the rest. A machine that changes rank glides to its place; one that enters
 * or leaves the rows grows in or shrinks out.
 */
export function PipelineFleet() {
  const app = useApp();
  const rows = createMemo(() => fleetMachineRows(app.fleet.workers(), app.fleet.loadByWorker()));
  const fleetLoad = createMemo(() => app.fleet.fleetCapacity().load?.score ?? null);
  const fleetLoadPct = createMemo(() => {
    const score = fleetLoad();
    return score == null ? null : Math.round(score * 100);
  });
  const activeTasks = createMemo(() => app.fleet.fleetCapacity().active_sessions);
  const slotsByWorker = createMemo(() => countWorkerSlots(app.fleet.tasks(), app.work.items()));
  const slotsOf = (w: Worker) => slotsByWorker().get(w.id) ?? w.active_tasks ?? 0;

  // PresenceList grows and shrinks the rows that enter and leave the shown ones; this glides
  // the rows that stay to their new rank.
  let sectionEl: HTMLElement | undefined;
  createFlip({
    host: () => sectionEl,
    keys: () => rows().shown.map(flipIdOf),
    enter: false,
    leave: false,
  });

  return (
    <Show when={!app.ui.firstRun() && app.fleet.workers().length > 0}>
      <section
        ref={(el) => {
          sectionEl = el;
        }}
        class="sy-pipeline-fleet shrink-0"
        aria-labelledby="sy-pipeline-fleet-heading"
        data-testid="pipeline-fleet-section"
      >
        <div class="sy-pipeline-band-hdr">
          <span class="sy-pipeline-band-title" id="sy-pipeline-fleet-heading">
            Fleet
          </span>
        </div>
        <div class="px-2 pt-0.5 flex items-center gap-2" data-testid="pipeline-fleet-total">
          <h3 class="m-0 fs-13.5 font-semibold text-[var(--sy-text)] truncate">Total Load</h3>
          <Show when={fleetLoadPct() !== null}>
            <span
              class="font-mono-ide fs-11 shrink-0"
              style={{ color: loadTextColor(fleetLoad()) }}
              data-testid="pipeline-fleet-load"
            >
              {fleetLoadPct()}%
            </span>
          </Show>
          <span
            class="ml-auto font-mono-ide fs-11 text-[var(--sy-text-muted)] shrink-0"
            data-testid="pipeline-fleet-tasks"
          >
            {taskCountLabel(activeTasks())}
          </span>
        </div>
        <Show when={app.fleet.fleetMeters()}>
          {(mm) => (
            <div class="px-2 pt-1.5">
              <MachineMeters variant="compact" meters={mm()} cardPlacement="top-start" testId="pipeline-fleet-meters" />
            </div>
          )}
        </Show>
        <ul class="m-0 mt-1 p-0 list-none">
          <PresenceList each={rows().shown} gap={0.25} keyOf={(w) => w.id} flipId={flipIdOf}>
            {(w) => <FleetMachineRow worker={w()} slots={slotsOf(w())} />}
          </PresenceList>
        </ul>
        <Show when={rows().more > 0}>
          <a href="/fleet" class="sy-focusable sy-pipeline-more" data-testid="pipeline-fleet-more">
            {rows().more} more
          </a>
        </Show>
      </section>
    </Show>
  );
}
