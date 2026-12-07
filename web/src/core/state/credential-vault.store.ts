import { createSignal, type Accessor, type Setter } from 'solid-js';
import type {
  CreateCredentialRequest,
  CredentialProfileMeta,
  ImportCredentialRequest,
  UpdateCredentialRequest,
} from '../models/credential.models';
import type { ApiClientService } from '../services/api-client.service';

export class CredentialVaultStore {
  readonly profiles: Accessor<CredentialProfileMeta[]>;
  private readonly setProfiles: Setter<CredentialProfileMeta[]>;
  readonly loading: Accessor<boolean>;
  private readonly setLoading: Setter<boolean>;
  readonly error: Accessor<string | null>;
  private readonly setError: Setter<string | null>;

  constructor(private readonly api: ApiClientService) {
    const [profiles, setProfiles] = createSignal<CredentialProfileMeta[]>([]);
    this.profiles = profiles;
    this.setProfiles = setProfiles;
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
      const res = await this.api.listCredentials();
      this.setProfiles(res.credentials ?? []);
    } catch (err) {
      this.setError(err instanceof Error ? err.message : String(err));
    } finally {
      this.setLoading(false);
    }
  }

  applySnapshot(list: CredentialProfileMeta[]): void {
    this.setProfiles(list ?? []);
  }

  async create(req: CreateCredentialRequest): Promise<CredentialProfileMeta> {
    const created = await this.api.createCredential(req);
    this.setProfiles((list) => [...list.filter((p) => p.id !== created.id), created]);
    return created;
  }

  async importFromWorker(req: ImportCredentialRequest): Promise<CredentialProfileMeta> {
    const saved = await this.api.importCredentialFromWorker(req);
    this.setProfiles((list) => [...list.filter((p) => p.id !== saved.id), saved]);
    return saved;
  }

  async update(id: string, req: UpdateCredentialRequest): Promise<CredentialProfileMeta> {
    const updated = await this.api.updateCredential(id, req);
    this.setProfiles((list) => list.map((p) => (p.id === updated.id ? updated : p)));
    return updated;
  }

  async remove(id: string): Promise<void> {
    await this.api.deleteCredential(id);
    this.setProfiles((list) => list.filter((p) => p.id !== id));
  }
}
