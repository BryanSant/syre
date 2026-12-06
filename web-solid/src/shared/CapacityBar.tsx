import { Show, createMemo } from 'solid-js';
import { type CapacitySegments, capacityBarSegments, formatGB } from './capacity-logic';
import { Tooltip } from './Tooltip';
import './CapacityBar.css';

export { capacityBarSegments, formatGB };
export type { CapacitySegments };

export interface CapacityBarProps {
  totalMB?: number;
  usedMB?: number;
  syreMB?: number;
  reservedMB?: number;
  freeMB?: number;
  compact?: boolean;
  boostActive?: boolean;
  tone?: 'normal' | 'warn' | 'danger';
  class?: string;
}

/**
 * Horizontal segmented capacity bar shared by Fleet header, Machine rows,
 * Command header, Footer bar, and Settings preview.
 */
export function CapacityBar(props: CapacityBarProps) {
  const tone = () => props.tone ?? 'normal';

  const seg = createMemo(() =>
    capacityBarSegments(
      props.totalMB ?? 0,
      props.usedMB ?? 0,
      props.syreMB ?? 0,
      props.reservedMB ?? 0,
      props.freeMB,
    ),
  );

  return (
    <span class={['inline-flex items-center', props.class]}>
      <Tooltip text={seg().tooltip} triggerClass="w-full">
        <span
          class="sy-cap-track"
          style={{
            height: `${props.compact ? 6 : 8}px`,
            'min-width': `${props.compact ? 56 : 120}px`,
          }}
          role="img"
          aria-label={seg().tooltip}
          data-testid="capacity-bar"
        >
          <Show when={seg().syrePct > 0}>
            <span
              class={[
                'sy-cap-syre h-full',
                {
                  'sy-cap-syre-boost': !!props.boostActive && tone() === 'normal',
                  'sy-cap-syre-tight': tone() === 'warn',
                  'sy-cap-syre-full': tone() === 'danger',
                },
              ]}
              style={{ width: `${seg().syrePct}%` }}
            />
          </Show>
          <Show when={seg().hostPct > 0}>
            <span class="sy-cap-host h-full" style={{ width: `${seg().hostPct}%` }} />
          </Show>
          <Show when={seg().freePct > 0}>
            <span class="sy-cap-free h-full" style={{ width: `${seg().freePct}%` }} />
          </Show>
          <Show when={seg().reservedPct > 0}>
            <span class="sy-cap-reserved h-full" style={{ width: `${seg().reservedPct}%` }} />
          </Show>
        </span>
      </Tooltip>
    </span>
  );
}

export default CapacityBar;
