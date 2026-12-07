import type { ApiClientService } from '../../core/services/api-client.service';
import type { CredentialInput, ExternalRegistry, ImagePush, PushTarget, RegistryProject } from './registry.models';

/** The registry's REST API (internal/registry/registryapi): a project's repositories, delete a tag. */
export class RegistryApiService {
  constructor(private readonly api: ApiClientService) {}

  /** A project's key and repositories with their tags. */
  project(projectId: string): Promise<RegistryProject> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/registry`);
  }

  /** Deletes a tag; the image goes once nothing else names it. */
  deleteTag(repoId: string, tag: string): Promise<{ ok: boolean }> {
    return this.api.request(
      `/api/registry/repositories/${encodeURIComponent(repoId)}/tags/${encodeURIComponent(tag)}`,
      { method: 'DELETE' },
    );
  }

  /** External registries with their credentials' public parts (never a secret). */
  registries(): Promise<{ registries: ExternalRegistry[] }> {
    return this.api.request('/api/registries');
  }

  /** Sets a registry's credential (secrets are sealed on the hub and never come back). */
  setCredential(host: string, input: CredentialInput): Promise<ExternalRegistry> {
    return this.api.request(`/api/registries/${encodeURIComponent(host)}/credential`, {
      method: 'PUT',
      body: JSON.stringify(input),
    });
  }

  deleteCredential(host: string): Promise<{ ok: boolean }> {
    return this.api.request(`/api/registries/${encodeURIComponent(host)}/credential`, { method: 'DELETE' });
  }

  /** Signs in with the credential now (502 {error, registry} when refused). */
  check(host: string): Promise<ExternalRegistry> {
    return this.api.request(`/api/registries/${encodeURIComponent(host)}/check`, { method: 'POST', body: '{}' });
  }

  pushTargets(projectId: string, limit = 30): Promise<{ targets: PushTarget[]; pushes: ImagePush[] }> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/push-targets?limit=${limit}`);
  }

  addPushTarget(projectId: string, image: string, repository: string): Promise<PushTarget> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/push-targets`, {
      method: 'POST',
      body: JSON.stringify({ image, repository }),
    });
  }

  deletePushTarget(id: string): Promise<{ ok: boolean }> {
    return this.api.request(`/api/push-targets/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  retryPush(id: string): Promise<ImagePush> {
    return this.api.request(`/api/pushes/${encodeURIComponent(id)}/retry`, { method: 'POST', body: '{}' });
  }
}
