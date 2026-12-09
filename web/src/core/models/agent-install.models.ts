import type { SubscriptionProviderId } from './subscription.models';

/** Go protocol.AgentInstallState: a machine installing an agent's CLI (Add Agent). */
export type AgentInstallState = 'installing' | 'installed' | 'present' | 'failed' | 'unsupported';

/** Go protocol.AgentUpdateMethod, as an install reports it. */
export type AgentInstallMethod = 'npm' | 'pnpm' | 'bun' | 'homebrew' | 'mise' | 'native' | 'installer';

/** The agent_install.status message: a machine's progress installing an agent's CLI. */
export interface AgentInstallStatus {
  worker_id: string;
  agent: SubscriptionProviderId;
  state: AgentInstallState;
  version?: string;
  method?: AgentInstallMethod;
  error?: string;
}

/** Whether a state ends the install. */
export function installDone(state: AgentInstallState): boolean {
  switch (state) {
    case 'installing':
      return false;
    case 'installed':
    case 'present':
    case 'failed':
    case 'unsupported':
      return true;
  }
}
