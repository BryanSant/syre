import { Show, createMemo } from 'solid-js';
import type { Worker } from '../../core/models/syre.models';
import { LabelChips } from './LabelChips';
import { machineSpec } from './machine-specs';

export interface MachineSummaryProps {
  worker: Worker;
  showLabels?: boolean;
  class?: string;
}

/**
 * Status dot, name, labels and a one-line spec: a machine in the machine table's name cell
 * and in the target picker's popover.
 */
export function MachineSummary(props: MachineSummaryProps) {
  const online = createMemo(() => props.worker.status === 'online');
  const labels = createMemo(() => props.worker.labels ?? []);
  const line = createMemo(() => {
    const spec = machineSpec(props.worker);
    return online() ? spec : ['Offline', spec].filter(Boolean).join(' · ');
  });

  return (
    <span class={['flex items-start gap-2 min-w-0', props.class]}>
      <span
        class={[
          'mt-[5px] h-1.5 w-1.5 rounded-full shrink-0',
          {
            'bg-[var(--sy-green)]': online(),
            'bg-[var(--sy-text-muted)]': !online(),
          },
        ]}
        role="img"
        aria-label={online() ? 'Online' : 'Offline'}
      />
      <span class="flex-1 min-w-0 flex flex-col gap-0.5">
        <span class="flex items-center gap-1.5 min-w-0 flex-wrap">
          <span
            class="sy-menu-label truncate text-[var(--sy-text)]"
            data-testid="machine-summary-name"
          >
            {props.worker.name}
          </span>
          <Show when={(props.showLabels ?? true) && labels().length > 0}>
            <LabelChips labels={labels()} />
          </Show>
        </span>
        <span class="sy-menu-desc block truncate">{line()}</span>
      </span>
    </span>
  );
}

export default MachineSummary;
