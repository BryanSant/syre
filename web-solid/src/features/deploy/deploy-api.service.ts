import type { ApiClientService } from '../../core/services/api-client.service';
import type { DeployView, Environment, EnvironmentKind, Release, SecretSet } from './deploy.models';

/** The fields of an environment a person sets (POST/PATCH). */
export interface EnvironmentInput {
  name?: string;
  kind?: EnvironmentKind;
  requires_approval?: boolean;
  position?: number;
}

/**
 * The deploy domain's REST API (internal/deploy/deployhttp): environments, their targets
 * and secret sets (values write-only), releases, deploys, and approving a deploy (a
 * person's session only: MCP credentials never reach these routes).
 */
export class DeployApiService {
  constructor(private readonly api: ApiClientService) {}

  listEnvironments(projectId: string): Promise<Environment[]> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/environments`);
  }

  createEnvironment(projectId: string, input: EnvironmentInput): Promise<Environment> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/environments`, {
      method: 'POST',
      body: JSON.stringify(input),
    });
  }

  updateEnvironment(id: string, input: EnvironmentInput): Promise<Environment> {
    return this.api.request(`/api/environments/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(input),
    });
  }

  deleteEnvironment(id: string): Promise<{ ok: boolean }> {
    return this.api.request(`/api/environments/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  addTarget(id: string, machine: string): Promise<Environment> {
    return this.api.request(`/api/environments/${encodeURIComponent(id)}/targets`, {
      method: 'POST',
      body: JSON.stringify({ machine }),
    });
  }

  removeTarget(id: string, machine: string): Promise<Environment> {
    return this.api.request(
      `/api/environments/${encodeURIComponent(id)}/targets/${encodeURIComponent(machine)}`,
      { method: 'DELETE' },
    );
  }

  /** Sets (adds or replaces) and removes keys of a secret set; other keys keep their values. */
  putSecretSet(
    id: string,
    name: string,
    values: Record<string, string>,
    remove: string[] = [],
  ): Promise<SecretSet> {
    return this.api.request(
      `/api/environments/${encodeURIComponent(id)}/secret-sets/${encodeURIComponent(name)}`,
      {
        method: 'PUT',
        body: JSON.stringify({ values, remove }),
      },
    );
  }

  deleteSecretSet(id: string, name: string): Promise<{ ok: boolean }> {
    return this.api.request(
      `/api/environments/${encodeURIComponent(id)}/secret-sets/${encodeURIComponent(name)}`,
      { method: 'DELETE' },
    );
  }

  /** Asks for a deploy of the previous environment's release into this one. */
  promote(id: string): Promise<DeployView> {
    return this.api.request(`/api/environments/${encodeURIComponent(id)}/promote`, {
      method: 'POST',
      body: '{}',
    });
  }

  /** Asks for a deploy of the release this environment ran before. */
  rollback(id: string): Promise<DeployView> {
    return this.api.request(`/api/environments/${encodeURIComponent(id)}/rollback`, {
      method: 'POST',
      body: '{}',
    });
  }

  listReleases(projectId: string, limit?: number): Promise<Release[]> {
    return this.api.request(
      `/api/projects/${encodeURIComponent(projectId)}/releases${limit ? `?limit=${limit}` : ''}`,
    );
  }

  getRelease(id: string): Promise<Release> {
    return this.api.request(`/api/releases/${encodeURIComponent(id)}`);
  }

  listDeploys(
    filter: { project?: string; environment?: string; state?: string; limit?: number } = {},
  ): Promise<DeployView[]> {
    const sp = new URLSearchParams();
    for (const [k, v] of Object.entries(filter)) {
      if (v !== undefined && v !== '') sp.set(k, String(v));
    }
    const qs = sp.toString();
    return this.api.request(`/api/deploys${qs ? '?' + qs : ''}`);
  }

  approve(id: string): Promise<DeployView> {
    return this.api.request(`/api/deploys/${encodeURIComponent(id)}/approve`, {
      method: 'POST',
      body: '{}',
    });
  }

  deny(id: string, note?: string): Promise<DeployView> {
    return this.api.request(`/api/deploys/${encodeURIComponent(id)}/deny`, {
      method: 'POST',
      body: JSON.stringify({ note: note ?? '' }),
    });
  }
}
