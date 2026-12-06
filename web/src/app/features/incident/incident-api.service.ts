import { Injectable, inject } from '@angular/core';
import { ApiClientService } from '../../core/services/api-client.service';
import { IncidentState, IncidentView } from './incident.models';

/**
 * The incident domain's REST API (internal/incident/incidenthttp). Every route is a
 * person's: MCP credentials never reach them (the Orchestrator reads incidents with
 * inspect kind=incident).
 */
@Injectable({ providedIn: 'root' })
export class IncidentApiService {
  private readonly api = inject(ApiClientService);

  /** Incidents, newest opened first. project: an id, sid or name. */
  list(filter: { project?: string; environment?: string; state?: IncidentState; limit?: number } = {}): Promise<IncidentView[]> {
    const sp = new URLSearchParams();
    for (const [k, v] of Object.entries(filter)) if (v !== undefined && v !== '') sp.set(k, String(v));
    const qs = sp.toString();
    return this.api.request(`/api/incidents${qs ? '?' + qs : ''}`);
  }

  /** One incident with its machines, timeline and fixes. */
  get(id: string): Promise<IncidentView> {
    return this.api.request(`/api/incidents/${encodeURIComponent(id)}`);
  }

  /** Files its issue now, whatever the project's cap. */
  fileIssue(id: string): Promise<IncidentView> {
    return this.api.request(`/api/incidents/${encodeURIComponent(id)}/file`, { method: 'POST', body: '{}' });
  }

  /** Resolves it by hand (say, for a service that was removed). */
  resolve(id: string): Promise<IncidentView> {
    return this.api.request(`/api/incidents/${encodeURIComponent(id)}/resolve`, { method: 'POST', body: '{}' });
  }
}
