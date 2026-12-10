import { For, Show, createMemo, createSignal } from 'solid-js';
import type { MachineMeters as Meters, ResourceMeter } from '../core/models/syre.models';
import {
  METER_CELLS,
  METER_LABEL,
  METER_RESOURCES,
  METER_SHORT,
  type MeterResource,
  limitPercent,
  meterBrief,
  meterCard,
  meterCells,
  roomText,
  usedPercent,
} from './machine-meters';
import { Contained } from './Contained';
import { type PopoverPlacement, SyPopover } from './Popover';
import { Tooltip } from './Tooltip';
import './MachineMeters.css';

type MachineMetersVariant = 'full' | 'compact';

interface MachineMetersProps {
  /** The hub's meters for a machine, or the fleet pool's (sumMeters); absent: no data yet. */
  meters?: Meters | null;
  /** Full (Fleet header, machine detail, policy preview) or compact (rows, tight spots). */
  variant: MachineMetersVariant;
  /** Hover/focus card and tap popover (default true). Off inside a link, which has its own. */
  interactive?: boolean;
  /** The always-visible legend under the full meters (default true). */
  legend?: boolean;
  /** Where the compact meters' tap card opens (default below; above at a panel's foot). */
  cardPlacement?: PopoverPlacement;
  class?: string;
  testId?: string;
}

/**
 * One meter's 20 cells and its admission-limit tick. Its accessible name is its card, or
 * with brief (inside a link, whose name it becomes part of) the percent and the room.
 */
function MeterCells(props: { resource: MeterResource; meter: ResourceMeter | undefined; brief?: boolean }) {
  const cells = createMemo(() => meterCells(props.meter));
  const tick = createMemo(() => limitPercent(props.meter));
  return (
    <span
      class="sy-meter-cells"
      role="img"
      aria-label={props.brief ? meterBrief(props.resource, props.meter) : meterCard(props.resource, props.meter)}
      data-testid={`meter-${props.resource}`}
      data-limit={tick() === null ? undefined : tick()!.toFixed(1)}
    >
      <Show
        when={cells().length > 0}
        fallback={
          <For each={Array.from({ length: METER_CELLS }, () => 'none')} keyed={false}>
            {() => <span class="sy-meter-cell" data-cell="none" />}
          </For>
        }
      >
        <For each={cells()} keyed={false}>
          {(c) => <span class="sy-meter-cell" data-cell={c()} />}
        </For>
      </Show>
      <Show when={tick() !== null}>
        <span class="sy-meter-tick" style={{ left: `${tick()}%` }} data-testid={`meter-${props.resource}-limit`} />
      </Show>
    </span>
  );
}

function pctText(m: ResourceMeter | undefined): string {
  const p = usedPercent(m);
  return p === null ? '–' : `${p}%`;
}

/** The legend: what the four parts and the tick mean (always visible beside full meters). */
function MeterLegend(props: { class?: string; unsplit?: boolean }) {
  return (
    <ul class={['sy-meter-legend', props.class]} aria-label="Meter legend" data-testid="meter-legend">
      <li class="sy-meter">
        <span class="sy-meter-cell" data-cell="agents" aria-hidden="true" />
        Syre agents
      </li>
      <li class="sy-meter">
        <span class="sy-meter-cell" data-cell="other" aria-hidden="true" />
        Other programs
      </li>
      <Show when={props.unsplit}>
        <li class="sy-meter" data-testid="meter-legend-unsplit">
          <span class="sy-meter-cell" data-cell="used" aria-hidden="true" />
          In use (Syre's share not measured yet)
        </li>
      </Show>
      <li class="sy-meter">
        <span class="sy-meter-cell" data-cell="free" aria-hidden="true" />
        Free
      </li>
      <li class="sy-meter">
        <span class="sy-meter-cell" data-cell="held" aria-hidden="true" />
        Held back for you
      </li>
      <li>
        <span class="sy-meter-legend-tick" aria-hidden="true" />
        New work starts only left of this line
      </li>
    </ul>
  );
}

/** A full meter row: label and percent, the meter, the room for new work. */
function FullRow(props: { resource: MeterResource; meter: ResourceMeter | undefined; interactive: boolean }) {
  const card = createMemo(() => meterCard(props.resource, props.meter));
  const inner = () => (
    <>
      <span class="sy-meter-label">
        {METER_LABEL[props.resource]}
        <span class="sy-meter-pct font-mono-ide">{pctText(props.meter)}</span>
      </span>
      <MeterCells resource={props.resource} meter={props.meter} />
      <span
        class="sy-meter-room"
        data-full={props.meter?.full ? '' : undefined}
        data-testid={`meter-${props.resource}-room`}
      >
        {roomText(props.meter)}
      </span>
    </>
  );
  return (
    <Show
      when={props.interactive}
      fallback={
        <div class="sy-meter sy-meter-row" data-resource={props.resource}>
          {inner()}
        </div>
      }
    >
      <SyPopover placement="bottom-start" gutter={6}>
        <Tooltip text={card()} wrap triggerClass="block w-full">
          <SyPopover.Trigger
            type="button"
            class="sy-meter sy-meter-row"
            data-resource={props.resource}
            aria-label={card()}
            data-testid={`meter-${props.resource}-trigger`}
            onClick={(ev: MouseEvent) => ev.stopPropagation()}
          >
            {inner()}
          </SyPopover.Trigger>
        </Tooltip>
        <SyPopover.Content
          class="z-50 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] shadow-lg px-3 py-2.5 outline-none"
          aria-label={`${METER_LABEL[props.resource]} meter`}
          data-testid={`meter-${props.resource}-card`}
          onClick={(ev: MouseEvent) => ev.stopPropagation()}
        >
          <p class="sy-meter-card">{card()}</p>
        </SyPopover.Content>
      </SyPopover>
    </Show>
  );
}

function CompactRows(props: { meters: Meters | null | undefined; brief?: boolean }) {
  return (
    <For each={METER_RESOURCES}>
      {(r) => (
        <span class="sy-meter" data-resource={r}>
          <span class="sy-meter-short">{METER_SHORT[r]}</span>
          <MeterCells resource={r} meter={props.meters?.[r]} brief={props.brief} />
          <span class="sy-meter-pct font-mono-ide">{pctText(props.meters?.[r])}</span>
        </span>
      )}
    </For>
  );
}

/**
 * The machine meters (design A, "cell meters"): one row per resource (CPU blue, memory
 * violet, disk teal), 20 separate cells each showing Syre's agents (solid), other programs
 * (faint), free (outlined) and what is held back for the user (hatched), and a tick at the
 * admission limit: new work starts only while usage stays left of it. Every number comes
 * from the hub (Go machine_meters.go), computed from the admission gate's own inputs.
 */
function Meters(props: MachineMetersProps) {
  const interactive = () => props.interactive ?? true;
  // The hover card would sit on top of the tap card: it stays shut while that is open.
  const [cardOpen, setCardOpen] = createSignal(false);
  const cards = createMemo(() => METER_RESOURCES.map((r) => meterCard(r, props.meters?.[r])));
  return (
    <Show
      when={props.variant === 'full'}
      fallback={
        <Show
          when={interactive()}
          fallback={
            <span class={['sy-meters sy-meters-compact', props.class]} data-testid={props.testId ?? 'machine-meters'}>
              <CompactRows meters={props.meters} brief />
            </span>
          }
        >
          <SyPopover placement={props.cardPlacement ?? 'bottom-start'} gutter={6} onOpenChange={setCardOpen}>
            <Tooltip text={cards().join('\n')} wrap disabled={cardOpen()} triggerClass="block w-full min-w-0">
              <SyPopover.Trigger
                type="button"
                class={['sy-meters sy-meters-compact', props.class]}
                aria-label={cards().join(' ')}
                data-testid={props.testId ?? 'machine-meters'}
                onClick={(ev: MouseEvent) => ev.stopPropagation()}
              >
                <CompactRows meters={props.meters} />
              </SyPopover.Trigger>
            </Tooltip>
            <SyPopover.Content
              class="z-50 rounded-[var(--sy-radius-md)] bg-[var(--sy-surface-1)] border border-[var(--sy-hairline)] shadow-lg px-3 py-2.5 outline-none"
              aria-label="Machine meters"
              data-testid="machine-meters-card"
              onClick={(ev: MouseEvent) => ev.stopPropagation()}
            >
              <For each={cards()} keyed={false}>
                {(c) => <p class="sy-meter-card">{c()}</p>}
              </For>
            </SyPopover.Content>
          </SyPopover>
        </Show>
      }
    >
      <div class={['sy-meters sy-meters-full', props.class]} data-testid={props.testId ?? 'machine-meters'}>
        <For each={METER_RESOURCES}>
          {(r) => <FullRow resource={r} meter={props.meters?.[r]} interactive={interactive()} />}
        </For>
        <Show when={props.legend ?? true}>
          <MeterLegend
            class="mt-1"
            unsplit={METER_RESOURCES.some((r) => meterCells(props.meters?.[r]).includes('used'))}
          />
        </Show>
      </div>
    </Show>
  );
}

/**
 * A machine's meters, in their own boundary: a meter that cannot be drawn says so in its
 * place, and the row, card or view it sits in keeps working.
 */
export function MachineMeters(props: MachineMetersProps) {
  return (
    <Contained name="These meters" inline>
      <Meters {...props} />
    </Contained>
  );
}
