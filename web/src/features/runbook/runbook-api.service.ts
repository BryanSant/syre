import type { ApiClientService } from '../../core/services/api-client.service';
import type { ApplicationState, ApplicationView, Proof, RunbookCard, RunbookView } from './runbook.models';

/**
 * The runbook domain's REST API (internal/runbook/runbookhttp): a project's runbooks, the
 * applications of one to an environment, their approval card, approving or denying (a
 * person's session only: MCP credentials never reach these routes), and proofs.
 */
export class RunbookApiService {
  constructor(private readonly api: ApiClientService) {}

  runbooks(projectId: string): Promise<RunbookView[]> {
    return this.api.request(`/api/projects/${encodeURIComponent(projectId)}/runbooks`);
  }

  /** Asks for the repo's latest runbook in an environment (201; 400 says why it cannot). */
  apply(projectId: string, repo: string, environment: string): Promise<ApplicationView> {
    return this.api.request(
      `/api/projects/${encodeURIComponent(projectId)}/runbooks/${encodeURIComponent(repo)}/apply`,
      { method: 'POST', body: JSON.stringify({ environment }) },
    );
  }

  applications(
    filter: { project?: string; environment?: string; states?: readonly ApplicationState[]; limit?: number } = {},
  ): Promise<ApplicationView[]> {
    const sp = new URLSearchParams();
    if (filter.project) sp.set('project', filter.project);
    if (filter.environment) sp.set('environment', filter.environment);
    if (filter.states?.length) sp.set('state', filter.states.join(','));
    if (filter.limit) sp.set('limit', String(filter.limit));
    const qs = sp.toString();
    return this.api.request(`/api/runbook-applications${qs ? '?' + qs : ''}`);
  }

  application(id: string): Promise<ApplicationView> {
    return this.api.request(`/api/runbook-applications/${encodeURIComponent(id)}`);
  }

  card(id: string): Promise<RunbookCard> {
    return this.api.request(`/api/runbook-applications/${encodeURIComponent(id)}/card`);
  }

  approve(id: string): Promise<ApplicationView> {
    return this.api.request(`/api/runbook-applications/${encodeURIComponent(id)}/approve`, { method: 'POST', body: '{}' });
  }

  deny(id: string, note?: string): Promise<ApplicationView> {
    return this.api.request(`/api/runbook-applications/${encodeURIComponent(id)}/deny`, {
      method: 'POST',
      body: JSON.stringify({ note: note ?? '' }),
    });
  }

  proof(id: string): Promise<Proof> {
    return this.api.request(`/api/runbook-proofs/${encodeURIComponent(id)}`);
  }
}
