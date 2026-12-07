import type { ApiClientService } from '../../core/services/api-client.service';
import type {
  MaintenanceResult,
  ScheduleChange,
  ScheduleRequest,
  ScheduleView,
  Verdict,
} from './maintenance.models';

/**
 * The maintenance domain's REST API (internal/maintenance/maintenancehttp): schedules,
 * their results, run now and file an issue (a person's session only). Bodies are strict on
 * the hub: an unknown member is refused.
 */
export class MaintenanceApiService {
  constructor(private readonly api: ApiClientService) {}

  list(filter: { project?: string; verdicts?: readonly Verdict[] } = {}): Promise<ScheduleView[]> {
    const sp = new URLSearchParams();
    if (filter.project) sp.set('project', filter.project);
    if (filter.verdicts?.length) sp.set('verdict', filter.verdicts.join(','));
    const qs = sp.toString();
    return this.api.request(`/api/maintenance${qs ? '?' + qs : ''}`);
  }

  get(id: string): Promise<ScheduleView> {
    return this.api.request(`/api/maintenance/${encodeURIComponent(id)}`);
  }

  create(req: ScheduleRequest): Promise<ScheduleView> {
    return this.api.request('/api/maintenance', { method: 'POST', body: JSON.stringify(req) });
  }

  update(id: string, change: ScheduleChange): Promise<ScheduleView> {
    return this.api.request(`/api/maintenance/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(change),
    });
  }

  /** Deletes a schedule and its results (204; its issue stays). */
  delete(id: string): Promise<void> {
    return this.api.requestNoContent(`/api/maintenance/${encodeURIComponent(id)}`, { method: 'DELETE' });
  }

  /** Runs it now (202). */
  run(id: string): Promise<ScheduleView> {
    return this.api.request(`/api/maintenance/${encodeURIComponent(id)}/run`, { method: 'POST', body: '{}' });
  }

  /** Files its issue now, whatever the project's cap of open maintenance issues. */
  file(id: string): Promise<ScheduleView> {
    return this.api.request(`/api/maintenance/${encodeURIComponent(id)}/file`, { method: 'POST', body: '{}' });
  }

  results(id: string, limit = 50): Promise<MaintenanceResult[]> {
    return this.api.request(`/api/maintenance/${encodeURIComponent(id)}/results?limit=${limit}`);
  }
}
