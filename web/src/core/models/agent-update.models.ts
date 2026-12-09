/**
 * Coding-agent CLI auto-updates (docs/design/agent-cli-updates.md): GET /api/agent-updates,
 * PUT /api/agent-updates/settings and the agent_update.status message. Updates are
 * automatic; pinning an agent is how a version is kept.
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

/**
 * Pinned agents (protocol.AgentPins): "" holds whatever version is installed, a version
 * holds exactly that version. An agent absent is not pinned.
 */
export type AgentPins = Partial<Record<AgentCli, string>>;

/** The hub's update state of one (machine, agent) pair (agentupdate.FleetAgentUpdateState). */
export type FleetAgentUpdateState =
  | 'idle'
  | 'waiting'
  | 'checking'
  | 'updating'
  | 'updated'
  | 'up_to_date'
  | 'failed'
  | 'unsupported'
  | 'rolled_back'
  | 'pinned';

/** Where the pin in force on a machine comes from (agentupdate.AgentPinScope). */
export type AgentPinScope = 'fleet' | 'machine';

/** How a machine upgrades an agent CLI (protocol.AgentUpdateMethod). */
export type AgentUpdateMethod =
  | 'npm'
  | 'pnpm'
  | 'bun'
  | 'homebrew'
  | 'mise'
  | 'native'
  | 'installer';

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
  /** Absent when the agent is not pinned on this machine. */
  pin_scope?: AgentPinScope;
  /** The version the pin names (absent: it holds the installed one). */
  pin_version?: string;
}

/** The fleet-wide settings: the switch, the check interval and the agents pinned everywhere. */
export interface AgentUpdateSettings {
  enabled: boolean;
  interval_hours: number;
  pin: AgentPins;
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
    case 'checking':
      return 'Checking';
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
    case 'rolled_back':
      return 'Rolled back';
    case 'pinned':
      return 'Pinned';
  }
}

/**
 * How the browser edits one agent's pin (not a wire type): not pinned (auto-updates, or on
 * a machine, the fleet's setting), held at the installed version, or held at a version.
 */
export type AgentPinMode = 'unpinned' | 'hold' | 'version';

export interface AgentPinDraft {
  mode: AgentPinMode;
  version: string;
}

/** A version a pin may name (protocol.ValidPinVersion). */
const PIN_VERSION = /^v?[0-9][0-9A-Za-z.+_-]{0,63}$/;

/** Each agent's pin as the editor shows it. */
export function pinDrafts(pins: AgentPins | undefined): Record<AgentCli, AgentPinDraft> {
  const out = {} as Record<AgentCli, AgentPinDraft>;
  for (const { id } of AGENT_CLIS) {
    const v = pins?.[id];
    out[id] =
      v === undefined
        ? { mode: 'unpinned', version: '' }
        : v === ''
          ? { mode: 'hold', version: '' }
          : { mode: 'version', version: v };
  }
  return out;
}

/** The pins to save, in AGENT_CLIS order, or the first version that isn't one. */
export function pinsFromDrafts(
  drafts: Record<AgentCli, AgentPinDraft>,
): { pins: AgentPins } | { error: string } {
  const pins: AgentPins = {};
  for (const { id, label } of AGENT_CLIS) {
    const d = drafts[id];
    switch (d.mode) {
      case 'unpinned':
        break;
      case 'hold':
        pins[id] = '';
        break;
      case 'version': {
        const v = d.version.trim();
        if (!PIN_VERSION.test(v)) return { error: `${label}: “${v}” is not a version (e.g. 2.1.0)` };
        pins[id] = v;
        break;
      }
    }
  }
  return { pins };
}

/** "claude held, codex 0.50.0" (or "none"), for an audit line. */
export function pinsText(pins: AgentPins | undefined): string {
  const parts = AGENT_CLIS.filter((a) => pins?.[a.id] !== undefined).map((a) =>
    pins?.[a.id] ? `${a.id} ${pins[a.id]}` : `${a.id} held`,
  );
  return parts.length ? parts.join(', ') : 'none';
}
