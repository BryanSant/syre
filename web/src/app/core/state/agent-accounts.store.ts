import { Injectable, computed, inject, signal } from '@angular/core';
import { AgentAccount, WorkerAgentAccount } from '../models/agent-chat.models';
import { accountHealth } from '../models/agent-usage';
import { ApiClientService } from '../services/api-client.service';

/** Groups the hub's flat accounts list (each carries its worker_id) by worker. */
export function accountsByWorker(accounts: WorkerAgentAccount[]): Record<string, AgentAccount[]> {
  const out: Record<string, AgentAccount[]> = {};
  for (const a of accounts) (out[a.worker_id] ??= []).push(a);
  return out;
}

/** Display order: default accounts first, then by agent and label. */
function sortAccounts(list: AgentAccount[]): AgentAccount[] {
  return [...list].sort(
    (a, b) => a.agent.localeCompare(b.agent) || Number(b.is_default) - Number(a.is_default) || a.label.localeCompare(b.label),
  );
}

export interface AccountRef {
  workerId: string;
  account: AgentAccount;
}

/** Agent accounts (subscriptions) per worker, from capabilities. */
@Injectable({ providedIn: 'root' })
export class AgentAccountsStore {
  private readonly api = inject(ApiClientService);

  readonly byWorker = signal<Record<string, AgentAccount[]>>({});
  readonly loaded = signal(false);
  readonly refreshing = signal(false);
  readonly error = signal('');

  /** Every account on every worker. */
  readonly all = computed<AccountRef[]>(() =>
    Object.entries(this.byWorker()).flatMap(([workerId, list]) => list.map((account) => ({ workerId, account }))),
  );

  /** Accounts that need the user to sign in again. */
  readonly loggedOut = computed(() => this.all().filter((r) => accountHealth(r.account) === 'logged_out'));

  accountsFor(workerId: string): AgentAccount[] {
    return this.byWorker()[workerId] ?? [];
  }

  find(workerId: string, accountId: string): AgentAccount | undefined {
    return this.accountsFor(workerId).find((a) => a.id === accountId);
  }

  async load(): Promise<void> {
    try {
      const { accounts } = await this.api.listAgentAccounts();
      const map = accountsByWorker(accounts);
      for (const k of Object.keys(map)) map[k] = sortAccounts(map[k]);
      this.byWorker.set(map);
      this.error.set('');
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Failed to load agent accounts');
    } finally {
      this.loaded.set(true);
    }
  }

  async refresh(workerId?: string, accountId?: string): Promise<void> {
    this.refreshing.set(true);
    try {
      await this.api.refreshAgentAccounts({ worker_id: workerId, account_id: accountId });
      await this.load();
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Refresh failed');
    } finally {
      this.refreshing.set(false);
    }
  }

  /**
   * Reads a setup-token account's usage through the worker's claude binary. The windows
   * arrive with the worker's next accounts report, not in this response.
   */
  async refreshUsage(workerId: string, accountId: string, mode: 'auto' | 'now'): Promise<void> {
    try {
      await this.api.refreshAgentAccounts({ worker_id: workerId, account_id: accountId, usage: mode });
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : 'Usage refresh failed');
    }
  }

  /** fleet.update {kind: agent_accounts, worker_id, accounts}. */
  applyWorkerAccounts(workerId: string, accounts: AgentAccount[]): void {
    if (!workerId) return;
    this.byWorker.update((m) => ({ ...m, [workerId]: sortAccounts(accounts ?? []) }));
    this.loaded.set(true);
  }

  removeWorker(workerId: string): void {
    this.byWorker.update((m) => {
      const { [workerId]: _, ...rest } = m;
      return rest;
    });
  }
}
