import { Show } from 'solid-js';
import type { AgentPinDraft, AgentPinMode } from '../core/models/agent-update.models';

export interface AgentPinPickerProps {
  /** The agent's display name, for the controls' accessible names. */
  label: string;
  value: AgentPinDraft;
  onChange: (next: AgentPinDraft) => void;
  /** What "not pinned" means here: auto-update (fleet) or the fleet's setting (machine). */
  unpinnedLabel: string;
  /** data-testid prefix: `${testId}` on the select, `${testId}-version` on the version. */
  testId: string;
  disabled?: boolean;
}

/**
 * One agent's pin: not pinned, held at the installed version, or held at a version
 * (protocol.AgentPins). The version field shows only for the last.
 */
export function AgentPinPicker(props: AgentPinPickerProps) {
  return (
    <span class="inline-flex items-center gap-1.5">
      <select
        class="sy-field sy-field-sm"
        aria-label={`${props.label} updates`}
        data-testid={props.testId}
        value={props.value.mode}
        disabled={props.disabled}
        onChange={(e) =>
          props.onChange({ mode: e.currentTarget.value as AgentPinMode, version: props.value.version })
        }
      >
        <option value="unpinned">{props.unpinnedLabel}</option>
        <option value="hold">Hold installed version</option>
        <option value="version">Pin to version</option>
      </select>
      <Show when={props.value.mode === 'version'}>
        <input
          class="sy-field sy-field-sm w-24 font-mono-ide"
          aria-label={`${props.label} pinned version`}
          data-testid={`${props.testId}-version`}
          placeholder="2.1.0"
          value={props.value.version}
          disabled={props.disabled}
          onInput={(e) => props.onChange({ mode: 'version', version: e.currentTarget.value })}
        />
      </Show>
    </span>
  );
}

export default AgentPinPicker;
