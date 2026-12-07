import { Injectable, inject } from '@angular/core';
import { ApiClientService } from '../../core/services/api-client.service';
import { RegistryProject } from './registry.models';

/** The registry's REST API (internal/registry/registryapi): a project's repositories, delete a tag. */
@Injectable({ providedIn: 'root' })
export class RegistryApiService {
  private readonly api = inject(ApiClientService);

  /** A project's key and repositories with their tags. */
  project(projectId: string): Promise<RegistryProject> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/registry`);
  }

  /** Deletes a tag; the image goes once nothing else names it. */
  deleteTag(repoId: string, tag: string): Promise<{ ok: boolean }> {
    return this.api.request(`/api/registry/repositories/${encodeURIComponent(repoId)}/tags/${encodeURIComponent(tag)}`, {
      method: 'DELETE',
    });
  }
}
