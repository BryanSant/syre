/**
 * Coding-agent CLI auto-updates (docs/design/agent-cli-updates.md): GET /api/agent-updates,
 * PUT /api/agent-updates/settings and the agent_update.status message.
 */

/** An agent whose CLI Syre keeps current (protocol.AgentCLI). */
export type AgentCli =
  | 'claude'
  | 'codex'
  | 'copilot'
  | 'grok'
  | 'agy'
  | 'muse'
  | 'opencode'
  | 'kiro'
  | 'pi';

/** Every AgentCli, in protocol.AgentCLIs order, with its display name. */
export const AGENT_CLIS: readonly { id: AgentCli; label: string }[] = [
  { id: 'claude', label: 'Claude' },
  { id: 'codex', label: 'Codex' },
  { id: 'copilot', label: 'Copilot' },
  { id: 'grok', label: 'Grok' },
  { id: 'agy', label: 'Antigravity' },
  { id: 'muse', label: 'Muse' },
  { id: 'opencode', label: 'OpenCode' },
  { id: 'kiro', label: 'Kiro' },
  { id: 'pi', label: 'Pi' },
];

/** The hub's update state of one (machine, agent) pair (controller.FleetAgentUpdateState). */
export type FleetAgentUpdateState =
  | 'idle'
  | 'waiting'
  | 'updating'
  | 'updated'
  | 'up_to_date'
  | 'failed'
  | 'unsupported'
  | 'opted_out';

/** How a machine upgrades an agent CLI (protocol.AgentUpdateMethod). */
export type AgentUpdateMethod = 'npm' | 'pnpm' | 'bun' | 'homebrew' | 'mise' | 'native';

export interface AgentUpdateEntry {
  worker_id: string;
  worker_name: string;
  agent: AgentCli;
  version?: string;
  state: FleetAgentUpdateState;
  method?: AgentUpdateMethod;
  detail?: string;
  busy: number;
  updated_at?: string;
}

/** The fleet-wide settings: the switch, the check interval and the agents opted out. */
export interface AgentUpdateSettings {
  enabled: boolean;
  interval_hours: number;
  opt_out: AgentCli[];
}

export interface AgentUpdateFleetStatus {
  entries: AgentUpdateEntry[];
  settings: AgentUpdateSettings;
}

/** A state in a few words, for a machine's line under its agent. */
export function agentUpdateStateLabel(state: FleetAgentUpdateState): string {
  switch (state) {
    case 'idle':
      return 'Not checked yet';
    case 'waiting':
      return 'Waiting';
    case 'updating':
      return 'Updating';
    case 'updated':
      return 'Updated';
    case 'up_to_date':
      return 'Up to date';
    case 'failed':
      return 'Failed';
    case 'unsupported':
      return 'Not updated by Syre';
    case 'opted_out':
      return 'Auto-update off';
  }
}
