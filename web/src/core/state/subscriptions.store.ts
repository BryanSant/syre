import { createSignal, type Accessor, type Setter } from 'solid-js';
import type {
  CreateSubscriptionRequest,
  SubscriptionMeta,
  ImportSubscriptionRequest,
  SubscriptionProviderId,
  UpdateSubscriptionRequest,
} from '../models/subscription.models';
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
      const res = await this.api.listSubscriptions();
      this.setList(res.subscriptions ?? []);
      this.setLoaded(true);
    } catch (err) {
      this.setError(err instanceof Error ? err.message : String(err));
    } finally {
      this.setLoading(false);
    }
  }

  applySnapshot(list: SubscriptionMeta[]): void {
    this.setList(list ?? []);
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
