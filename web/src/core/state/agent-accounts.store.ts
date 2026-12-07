import { createMemo, createSignal, type Accessor, type Setter } from 'solid-js';
import type { AgentAccount, FleetAccount } from '../models/agent-chat.models';
import { accountHealth } from '../models/agent-usage';
import type { ApiClientService } from '../services/api-client.service';
import type { FleetStore } from './fleet.store';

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
export class AgentAccountsStore {
  readonly accounts: Accessor<FleetAccount[]>;
  private readonly setAccounts: Setter<FleetAccount[]>;
  readonly loaded: Accessor<boolean>;
  private readonly setLoaded: Setter<boolean>;
  readonly refreshing: Accessor<boolean>;
  private readonly setRefreshing: Setter<boolean>;
  readonly error: Accessor<string>;
  private readonly setError: Setter<string>;

  /** Subscriptions that need the user to sign in again. */
  readonly loggedOut: Accessor<FleetAccount[]>;

  constructor(
    private readonly api: ApiClientService,
    private readonly fleet: FleetStore,
  ) {
    const [accounts, setAccounts] = createSignal<FleetAccount[]>([]);
    this.accounts = accounts;
    this.setAccounts = setAccounts;
    const [loaded, setLoaded] = createSignal(false);
    this.loaded = loaded;
    this.setLoaded = setLoaded;
    const [refreshing, setRefreshing] = createSignal(false);
    this.refreshing = refreshing;
    this.setRefreshing = setRefreshing;
    const [error, setError] = createSignal('');
    this.error = error;
    this.setError = setError;

    this.loggedOut = createMemo(() => this.accounts().filter((a) => accountHealth(a) === 'logged_out'));
  }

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
      this.setAccounts(sortAccounts(accounts ?? []));
      this.setError('');
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Failed to load agent accounts');
    } finally {
      this.setLoaded(true);
    }
  }

  /** Asks the keepers to re-check every subscription, or just accountId. */
  async refresh(accountId?: string): Promise<void> {
    this.setRefreshing(true);
    try {
      await this.api.refreshAgentAccounts({ account_id: accountId });
      await this.load();
    } catch (err) {
      this.setError(err instanceof Error ? err.message : 'Refresh failed');
    } finally {
      this.setRefreshing(false);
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
      this.setError(err instanceof Error ? err.message : 'Usage refresh failed');
    }
  }

  /** fleet.update {kind: agent_accounts, accounts}: the whole list. */
  apply(accounts: FleetAccount[]): void {
    this.setAccounts(sortAccounts(accounts ?? []));
    this.setLoaded(true);
  }
}
