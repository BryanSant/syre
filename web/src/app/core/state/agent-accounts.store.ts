import { Injectable, computed, inject, signal } from '@angular/core';
import { AgentAccount, FleetAccount } from '../models/agent-chat.models';
import { accountHealth } from '../models/agent-usage';
import { ApiClientService } from '../services/api-client.service';
import { FleetStore } from './fleet.store';

/** Display order: each agent's default subscription first, then by agent and label. */
function sortAccounts<T extends AgentAccount>(list: T[]): T[] {
  return [...list].sort(
    (a, b) => a.agent.localeCompare(b.agent) || Number(b.is_default) - Number(a.is_default) || a.label.localeCompare(b.label),
  );
}

/**
 * The fleet's subscriptions (SYR-2Q6YJ): one entry per credential profile in the hub's
 * vault, whichever machines can run it. A machine can use every subscription whose CLI it
 * has installed; one machine, the keeper, reads each one's login and usage.
 */
@Injectable({ providedIn: 'root' })
export class AgentAccountsStore {
  private readonly api = inject(ApiClientService);
  private readonly fleet = inject(FleetStore);

  readonly accounts = signal<FleetAccount[]>([]);
  readonly loaded = signal(false);
  readonly refreshing = signal(false);
  readonly error = signal('');

  /** Subscriptions that need the user to sign in again. */
  readonly loggedOut = computed(() => this.accounts().filter((a) => accountHealth(a) === 'logged_out'));

  /** The subscriptions a machine can run: those whose CLI it has installed. */
  accountsFor(workerId: string): FleetAccount[] {
    const agents = this.fleet.workersById()[workerId]?.agents;
    if (!agents) return [];
    return this.accounts().filter((a) => agents.includes(a.agent));
  }

  find(accountId: string): FleetAccount | undefined {
    return this.accounts().find((a) => a.id === accountId);
  }

  async load(): Promise<void> {
    try {
      const { accounts } = await this.api.listAgentAccounts();
      this.accounts.set(sortAccounts(accounts ?? []));
      this.error.set('');
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Failed to load agent accounts');
    } finally {
      this.loaded.set(true);
    }
  }

  /** Asks the keepers to re-check every subscription, or just accountId. */
  async refresh(accountId?: string): Promise<void> {
    this.refreshing.set(true);
    try {
      await this.api.refreshAgentAccounts({ account_id: accountId });
      await this.load();
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Refresh failed');
    } finally {
      this.refreshing.set(false);
    }
  }

  /**
   * Reads a setup-token account's usage through its keeper. The windows arrive with the
   * keeper's next report, not in this response.
   */
  async refreshUsage(accountId: string, mode: 'auto' | 'now'): Promise<void> {
    try {
      await this.api.refreshAgentAccounts({ account_id: accountId, usage: mode });
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Usage refresh failed');
    }
  }

  /** fleet.update {kind: agent_accounts, accounts}: the whole list. */
  apply(accounts: FleetAccount[]): void {
    this.accounts.set(sortAccounts(accounts ?? []));
    this.loaded.set(true);
  }
}
