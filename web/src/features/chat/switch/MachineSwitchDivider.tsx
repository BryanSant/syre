import { Show } from 'solid-js';
import type { MachineSwitch } from '../../../core/models/agent-chat.models';
import { Icon } from '../../../shared/Icon';
import { switchHeadline } from './machine-switch-logic';

/** A machine switch in the transcript: a divider saying where the chat went and how. */
export function MachineSwitchDivider(props: { detail: MachineSwitch; text: string }) {
  const h = () => switchHeadline(props.detail);
  return (
    <div class="flex items-center gap-2 fs-11.5 text-[var(--sy-text-muted)]" role="separator" aria-label={props.text || h().title} data-testid="machine-switched" title={props.text}>
      <span class="h-px flex-1 bg-[var(--sy-hairline)]" aria-hidden="true" />
      <Icon name="server" size={13} class="shrink-0" />
      <span class="min-w-0 text-center">
        <span class="font-medium text-[var(--sy-text-secondary)]">{h().title}</span> — {h().how}
      </span>
      <Show when={props.detail.from_offline}>
        <span class="shrink-0 rounded-full bg-[var(--sy-amber-soft)] px-1.5 text-[var(--sy-amber-fg)]" title="The old machine was offline: the files are the hub's latest stored turn's" data-testid="machine-switched-offline">
          offline: from the last stored turn
        </span>
      </Show>
      <span class="h-px flex-1 bg-[var(--sy-hairline)]" aria-hidden="true" />
    </div>
  );
}
