import { createSignal, type Accessor, type Setter } from 'solid-js';
import type { AgentUpdateFleetStatus, AgentUpdateSettings } from '../models/agent-update.models';
import type { ApiClientService } from '../services/api-client.service';

/**
 * Agent CLI updates (docs/design/agent-cli-updates.md): each (machine, agent) pair's
 * state and the fleet settings, from GET /api/agent-updates and kept live by the hub's
 * agent_update.status frames, so checking → updating → updated (or rolled_back) shows as
 * it happens.
 */
export class AgentUpdateStore {
  readonly status: Accessor<AgentUpdateFleetStatus | null>;
  private readonly setStatus: Setter<AgentUpdateFleetStatus | null>;
  readonly error: Accessor<string>;
  private readonly setError: Setter<string>;

  constructor(private readonly api: ApiClientService) {
    const [status, setStatus] = createSignal<AgentUpdateFleetStatus | null>(null);
    this.status = status;
    this.setStatus = setStatus;
    const [error, setError] = createSignal('');
    this.error = error;
    this.setError = setError;
  }

  async load(): Promise<void> {
    try {
      this.apply(await this.api.getAgentUpdates());
      this.setError('');
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Could not load agent CLI updates');
    }
  }

  /** A pushed or fetched status replaces the one held. */
  apply(st: AgentUpdateFleetStatus | null | undefined): void {
    if (!st) return;
    this.setStatus({ entries: st.entries ?? [], settings: st.settings });
  }

  /** Saves the settings; the hub's answer (and its broadcast) becomes the status. */
  async save(settings: AgentUpdateSettings): Promise<void> {
    this.apply(await this.api.putAgentUpdateSettings(settings));
  }
}
