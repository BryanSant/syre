import { createSignal, type Accessor, type Setter } from 'solid-js';
import type {
  AgentProfile,
  AgentSetupBinding,
  SetupScope,
  UpsertAgentProfileRequest,
} from '../models/agent-profile.models';
import type { ApiClientService } from '../services/api-client.service';

export class AgentProfilesStore {
  readonly profiles: Accessor<AgentProfile[]>;
  private readonly setProfiles: Setter<AgentProfile[]>;
  readonly bindings: Accessor<AgentSetupBinding[]>;
  private readonly setBindings: Setter<AgentSetupBinding[]>;
  readonly loading: Accessor<boolean>;
  private readonly setLoading: Setter<boolean>;
  readonly error: Accessor<string | null>;
  private readonly setError: Setter<string | null>;

  constructor(private readonly api: ApiClientService) {
    const [profiles, setProfiles] = createSignal<AgentProfile[]>([]);
    this.profiles = profiles;
    this.setProfiles = setProfiles;
    const [bindings, setBindings] = createSignal<AgentSetupBinding[]>([]);
    this.bindings = bindings;
    this.setBindings = setBindings;
    const [loading, setLoading] = createSignal(false);
    this.loading = loading;
    this.setLoading = setLoading;
    const [error, setError] = createSignal<string | null>(null);
    this.error = error;
    this.setError = setError;
  }

  async refresh(): Promise<void> {
    this.setLoading(true);
    this.setError(null);
    try {
      const [pRes, bRes] = await Promise.all([
        this.api.listAgentProfiles(),
        this.api.listAgentSetupBindings(),
      ]);
      this.setProfiles(pRes.profiles ?? []);
      this.setBindings(bRes.bindings ?? []);
    } catch (err) {
      this.setError(err instanceof Error ? err.message : String(err));
    } finally {
      this.setLoading(false);
    }
  }

  applySnapshot(list: AgentProfile[]): void {
    this.setProfiles(list ?? []);
  }

  async create(req: UpsertAgentProfileRequest): Promise<AgentProfile> {
    const created = await this.api.createAgentProfile(req);
    this.setProfiles((list) => [...list.filter((p) => p.id !== created.id), created]);
    return created;
  }

  async update(id: string, req: Partial<UpsertAgentProfileRequest>): Promise<AgentProfile> {
    const updated = await this.api.updateAgentProfile(id, req);
    this.setProfiles((list) => list.map((p) => (p.id === updated.id ? updated : p)));
    return updated;
  }

  async remove(id: string): Promise<void> {
    await this.api.deleteAgentProfile(id);
    this.setProfiles((list) => list.filter((p) => p.id !== id));
  }

  async upsertBinding(req: Omit<AgentSetupBinding, 'updated_at'>): Promise<AgentSetupBinding> {
    const saved = await this.api.upsertAgentSetupBinding(req);
    this.setBindings((list) => [
      ...list.filter((b) => !(b.scope_type === saved.scope_type && b.scope_id === saved.scope_id)),
      saved,
    ]);
    return saved;
  }

  async deleteBinding(scopeType: SetupScope, scopeId: string): Promise<void> {
    await this.api.deleteAgentSetupBinding(scopeType, scopeId);
    this.setBindings((list) => list.filter((b) => !(b.scope_type === scopeType && b.scope_id === scopeId)));
  }
}
