import { createSignal, type Accessor, type Setter } from 'solid-js';
import type {
  AgentRoster,
  CreateSubscriptionRequest,
  SubscriptionMeta,
  ImportSubscriptionRequest,
  SubscriptionProviderId,
  UpdateSubscriptionRequest,
} from '../models/subscription.models';
import type { LoginFlowKind } from '../models/agent-chat.models';
import type { ApiClientService } from '../services/api-client.service';

/** The fleet's subscriptions: one per agent account, its sign-in shared by every machine. */
export class SubscriptionsStore {
  readonly list: Accessor<SubscriptionMeta[]>;
  private readonly setList: Setter<SubscriptionMeta[]>;
  readonly loading: Accessor<boolean>;
  private readonly setLoading: Setter<boolean>;
  readonly error: Accessor<string | null>;
  private readonly setError: Setter<string | null>;
  /** Whether the list has been fetched once (first run waits for it). */
  readonly loaded: Accessor<boolean>;
  private readonly setLoaded: Setter<boolean>;
  /** The arrangement of the agents: those set aside, their ranking, and whose order it is. */
  readonly roster: Accessor<AgentRoster>;
  private readonly setRoster: Setter<AgentRoster>;
  /** Whether the Add Agent wizard is open. */
  readonly addAgentOpen: Accessor<boolean>;
  private readonly setAddAgentOpen: Setter<boolean>;
  /** The agent the wizard opens on, when it was opened for one (the footer's Set up). */
  readonly addAgentFor: Accessor<SubscriptionProviderId | null>;
  private readonly setAddAgentFor: Setter<SubscriptionProviderId | null>;

  constructor(private readonly api: ApiClientService) {
    const [list, setList] = createSignal<SubscriptionMeta[]>([]);
    this.list = list;
    this.setList = setList;
    const [loading, setLoading] = createSignal(false);
    this.loading = loading;
    this.setLoading = setLoading;
    const [error, setError] = createSignal<string | null>(null);
    this.error = error;
    this.setError = setError;
    const [loaded, setLoaded] = createSignal(false);
    this.loaded = loaded;
    this.setLoaded = setLoaded;
    const [roster, setRoster] = createSignal<AgentRoster>({
      inactive: [],
      order: [],
      by_use: false,
      arranged: false,
      login_flows: {},
    });
    this.roster = roster;
    this.setRoster = setRoster;
    const [addAgentOpen, setAddAgentOpen] = createSignal(false);
    this.addAgentOpen = addAgentOpen;
    this.setAddAgentOpen = setAddAgentOpen;
    const [addAgentFor, setAddAgentFor] = createSignal<SubscriptionProviderId | null>(null);
    this.addAgentFor = addAgentFor;
    this.setAddAgentFor = setAddAgentFor;
  }

  /**
   * Opens the Add Agent wizard, on agent when given. Every "Add agent" and "Set up"
   * entry point goes through here.
   */
  openAddAgent(agent?: SubscriptionProviderId): void {
    this.setAddAgentFor(agent ?? null);
    this.setAddAgentOpen(true);
  }

  closeAddAgent(): void {
    this.setAddAgentOpen(false);
  }

  async refresh(): Promise<void> {
    this.setLoading(true);
    this.setError(null);
    try {
      const [res, roster] = await Promise.all([this.api.listSubscriptions(), this.api.agentRoster()]);
      this.setList(res.subscriptions ?? []);
      this.applyRoster(roster);
      this.setLoaded(true);
    } catch (err) {
      this.setError(err instanceof Error ? err.message : String(err));
    } finally {
      this.setLoading(false);
    }
  }

  /** The kinds of sign-in agent's login may take (empty: none built in, or not loaded yet). */
  loginFlows(agent: string): readonly LoginFlowKind[] {
    return this.roster().login_flows[agent] ?? [];
  }

  /** The agents a person set aside: installed, but out of the roster and the footer. */
  inactiveAgents(): string[] {
    return this.roster().inactive;
  }

  private applyRoster(r: AgentRoster): void {
    this.setRoster({
      inactive: r.inactive ?? [],
      order: r.order ?? [],
      by_use: !!r.by_use,
      arranged: !!r.arranged,
      login_flows: r.login_flows ?? {},
    });
  }

  /** The hub's list after a change; the roster changes with it, so it is read again. */
  applySnapshot(list: SubscriptionMeta[]): void {
    this.setList(list ?? []);
    void this.api
      .agentRoster()
      .then((r) => this.applyRoster(r))
      .catch(() => undefined);
  }

  /**
   * Puts the subscriptions in the order of ids, shown at once; a refusal (the list changed
   * meanwhile) reads the hub's order again.
   */
  async reorder(ids: string[]): Promise<void> {
    const place = new Map(ids.map((id, i) => [id, i]));
    this.setList((list) => [...list].sort((a, b) => (place.get(a.id) ?? 0) - (place.get(b.id) ?? 0)));
    try {
      const res = await this.api.reorderSubscriptions(ids);
      this.setList(res.subscriptions ?? []);
      // The order is the person's now: the hub no longer orders by use.
      this.setRoster((r) => ({ ...r, arranged: true }));
    } catch (err) {
      await this.refresh();
      throw err;
    }
  }

  /** The subscriptions turned off: kept, but never picked for new work. */
  offIds(): Set<string> {
    return new Set(
      this.list()
        .filter((p) => p.status === 'disabled')
        .map((p) => p.id),
    );
  }

  /** Names the subscription the Orchestrator runs on ('' for none). */
  async crown(id: string): Promise<void> {
    const res = await this.api.setOrchestratorSubscription(id);
    this.setList(res.subscriptions ?? []);
  }

  /** Sets an agent aside, or offers it again. */
  async setAgentActive(agent: string, active: boolean): Promise<void> {
    this.applyRoster(await this.api.setAgentActive(agent, active));
  }

  async create(req: CreateSubscriptionRequest): Promise<SubscriptionMeta> {
    const created = await this.api.createSubscription(req);
    this.setList((list) => [...list.filter((p) => p.id !== created.id), created]);
    return created;
  }

  async importFromMachine(req: ImportSubscriptionRequest): Promise<SubscriptionMeta> {
    const saved = await this.api.importSubscriptionFromMachine(req);
    this.setList((list) => [...list.filter((p) => p.id !== saved.id), saved]);
    return saved;
  }

  async update(id: string, req: UpdateSubscriptionRequest): Promise<SubscriptionMeta> {
    const updated = await this.api.updateSubscription(id, req);
    this.setList((list) => list.map((p) => (p.id === updated.id ? updated : p)));
    return updated;
  }

  async remove(id: string): Promise<void> {
    await this.api.deleteSubscription(id);
    this.setList((list) => list.filter((p) => p.id !== id));
  }
}
