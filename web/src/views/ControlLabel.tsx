import type { ControlLabel as ControlLabelKind } from '../core/state/work-logic';
import './ControlLabel.css';

const LABELS: Record<ControlLabelKind, string> = {
  AUTO: 'Auto',
  ORCH: 'Orch',
  ASKING: 'Decision',
  HELD: 'Held',
  SUSPENDED: 'Suspended',
  YOU: 'You',
  STALE: 'Stale',
  QUEUED: 'Queued',
  IDLE: 'Idle',
  DONE: 'Done',
  FAILED: 'Failed',
  STOPPED: 'Stopped',
};

const DESCRIPTIONS: Record<ControlLabelKind, string> = {
  AUTO: 'Working on its own within policy',
  ORCH: 'Directed by the orchestrator',
  ASKING: 'Waiting on you',
  HELD: 'Held by you: nothing automatic happens to it',
  SUSPENDED: 'Suspended: its processes are frozen',
  YOU: 'You have control',
  STALE: 'No data from its machine: last known state',
  QUEUED: 'Queued: waiting for a free slot',
  IDLE: 'Idle: open and waiting for your next message',
  DONE: 'Finished',
  FAILED: 'Failed',
  STOPPED: 'Stopped (canceled or vetoed)',
};

export interface ControlLabelProps {
  label: ControlLabelKind;
  fixed?: boolean;
  class?: string;
}

export function ControlLabel(props: ControlLabelProps) {
  return (
    <span class={['inline-flex shrink-0', props.class]}>
      <span
        class={[
          'sy-annunciator',
          `sy-ann-${props.label.toLowerCase()}`,
          { 'w-[64px]': Boolean(props.fixed) },
        ]}
        data-control={props.label}
      >
        {LABELS[props.label]}
        <span class="sy-sr-only">: {DESCRIPTIONS[props.label]}</span>
      </span>
    </span>
  );
}
