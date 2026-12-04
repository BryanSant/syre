import { Injectable, inject, signal } from '@angular/core';
import {
  AgentProfile,
  AgentSetupBinding,
  UpsertAgentProfileRequest,
} from '../models/agent-profile.models';
import { ApiClientService } from '../services/api-client.service';

@Injectable({ providedIn: 'root' })
export class AgentProfilesStore {
  private readonly api = inject(ApiClientService);

  readonly profiles = signal<AgentProfile[]>([]);
  readonly bindings = signal<AgentSetupBinding[]>([]);
  readonly loading = signal(false);
  readonly error = signal<string | null>(null);

  async refresh(): Promise<void> {
    this.loading.set(true);
    this.error.set(null);
    try {
      const [pRes, bRes] = await Promise.all([
        this.api.listAgentProfiles(),
        this.api.listAgentSetupBindings(),
      ]);
      this.profiles.set(pRes.profiles ?? []);
      this.bindings.set(bRes.bindings ?? []);
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : String(err));
    } finally {
      this.loading.set(false);
    }
  }

  applySnapshot(list: AgentProfile[]): void {
    this.profiles.set(list ?? []);
  }

  async create(req: UpsertAgentProfileRequest): Promise<AgentProfile> {
    const created = await this.api.createAgentProfile(req);
    this.profiles.update((list) => [...list.filter((p) => p.id !== created.id), created]);
    return created;
  }

  async update(id: string, req: Partial<UpsertAgentProfileRequest>): Promise<AgentProfile> {
    const updated = await this.api.updateAgentProfile(id, req);
    this.profiles.update((list) => list.map((p) => (p.id === updated.id ? updated : p)));
    return updated;
  }

  async remove(id: string): Promise<void> {
    await this.api.deleteAgentProfile(id);
    this.profiles.update((list) => list.filter((p) => p.id !== id));
  }

  async upsertBinding(req: Omit<AgentSetupBinding, 'updated_at'>): Promise<AgentSetupBinding> {
    const saved = await this.api.upsertAgentSetupBinding(req);
    this.bindings.update((list) => [
      ...list.filter((b) => !(b.scope_type === saved.scope_type && b.scope_id === saved.scope_id)),
      saved,
    ]);
    return saved;
  }

  async deleteBinding(scopeType: string, scopeId: string): Promise<void> {
    await this.api.deleteAgentSetupBinding(scopeType, scopeId);
    this.bindings.update((list) => list.filter((b) => !(b.scope_type === scopeType && b.scope_id === scopeId)));
  }
}
