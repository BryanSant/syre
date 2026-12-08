import { useApp } from '../../../core/app-context';
import { Icon } from '../../../shared/Icon';
import { Tooltip } from '../../../shared/Tooltip';

export interface TimestampsToggleProps {
  /** Icon size in px. */
  size?: number;
  class?: string;
}

/** Shows or hides local wall-clock times on transcript entries (a per-device preference). */
export function TimestampsToggle(props: TimestampsToggleProps) {
  const app = useApp();
  const on = () => app.chatActivityPref.showTimestamps();
  const label = () => (on() ? 'Hide timestamps' : 'Show timestamps');
  return (
    <Tooltip text={label()}>
      <button
        type="button"
        class={['sy-icon-btn shrink-0', props.class, { 'bg-[var(--sy-raised)] text-[var(--sy-text)]': on() }]}
        data-testid="toggle-timestamps"
        aria-label={label()}
        aria-pressed={on() ? 'true' : 'false'}
        onClick={() => app.chatActivityPref.toggleTimestamps()}
      >
        <Icon name="clock" size={props.size ?? 15} />
      </button>
    </Tooltip>
  );
}
