import { Injectable, inject, signal } from '@angular/core';
import {
  CreateCredentialRequest,
  CredentialProfileMeta,
  ImportCredentialRequest,
  UpdateCredentialRequest,
} from '../models/credential.models';
import { ApiClientService } from '../services/api-client.service';

@Injectable({ providedIn: 'root' })
export class CredentialVaultStore {
  private readonly api = inject(ApiClientService);

  readonly profiles = signal<CredentialProfileMeta[]>([]);
  readonly loading = signal(false);
  readonly error = signal<string | null>(null);

  async refresh(): Promise<void> {
    this.loading.set(true);
    this.error.set(null);
    try {
      const res = await this.api.listCredentials();
      this.profiles.set(res.credentials ?? []);
    } catch (err) {
      this.error.set(err instanceof Error ? err.message : String(err));
    } finally {
      this.loading.set(false);
    }
  }

  applySnapshot(list: CredentialProfileMeta[]): void {
    this.profiles.set(list ?? []);
  }

  async create(req: CreateCredentialRequest): Promise<CredentialProfileMeta> {
    const created = await this.api.createCredential(req);
    this.profiles.update((list) => [...list.filter((p) => p.id !== created.id), created]);
    return created;
  }

  async importFromWorker(req: ImportCredentialRequest): Promise<CredentialProfileMeta> {
    const saved = await this.api.importCredentialFromWorker(req);
    this.profiles.update((list) => [...list.filter((p) => p.id !== saved.id), saved]);
    return saved;
  }

  async update(id: string, req: UpdateCredentialRequest): Promise<CredentialProfileMeta> {
    const updated = await this.api.updateCredential(id, req);
    this.profiles.update((list) => list.map((p) => (p.id === updated.id ? updated : p)));
    return updated;
  }

  async remove(id: string): Promise<void> {
    await this.api.deleteCredential(id);
    this.profiles.update((list) => list.filter((p) => p.id !== id));
  }
}
