import { Injectable, inject } from '@angular/core';
import { RepoMirror } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { GitSsh, SshKey } from './githost.models';

/**
 * The git host's REST API (internal/githost/githostapi): the SSH server, people's SSH
 * keys, a hosted repo's mirror.
 */
@Injectable({ providedIn: 'root' })
export class GithostApiService {
  private readonly api = inject(ApiClientService);

  ssh(): Promise<GitSsh> {
    return this.api.request('/api/git/ssh');
  }

  async listKeys(): Promise<SshKey[]> {
    const res = await this.api.request<{ keys: SshKey[] }>('/api/git/ssh-keys');
    return res.keys ?? [];
  }

  /** Adds a key: one line of an authorized_keys file; name defaults to its comment. */
  addKey(name: string, publicKey: string): Promise<SshKey> {
    return this.api.request('/api/git/ssh-keys', {
      method: 'POST',
      body: JSON.stringify({ name, public_key: publicKey }),
    });
  }

  deleteKey(id: string): Promise<void> {
    return this.api.request(`/api/git/ssh-keys/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  /** Mirrors a hosted repo to a machine (id, sid or name); '' stops mirroring. */
  async setMirror(repoId: string, machine: string): Promise<RepoMirror | null> {
    const res = await this.api.request<{ mirror: RepoMirror | null }>(
      `/api/git/repos/${encodeURIComponent(repoId)}/mirror`,
      { method: 'PUT', body: JSON.stringify({ machine }) },
    );
    return res.mirror ?? null;
  }
}
