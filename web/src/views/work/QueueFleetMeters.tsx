import { Show } from 'solid-js';
import { useApp } from '../../core/app-context';
import { MachineMeters } from '../../shared/MachineMeters';

/**
 * The fleet's meters, pinned as the Work Queue panel's last section (outside its scroll):
 * the whole fleet added up, as in the Fleet header, with a card per resource on hover or tap.
 */
export function QueueFleetMeters() {
  const app = useApp();
  return (
    <Show when={app.fleet.fleetMeters()}>
      {(mm) => (
        <section
          class="shrink-0 border-t border-[var(--sy-hairline)] px-3 pt-1.5 pb-2.5"
          aria-label="Fleet capacity"
          data-testid="queue-fleet-meters"
        >
          <div class="sy-queue-band-hdr px-0">
            <a href="/fleet" class="sy-queue-band-title no-underline hover:underline" data-testid="queue-fleet-link">
              Fleet
            </a>
          </div>
          <MachineMeters variant="compact" meters={mm()} cardPlacement="top-start" testId="queue-meters" />
        </section>
      )}
    </Show>
  );
}
