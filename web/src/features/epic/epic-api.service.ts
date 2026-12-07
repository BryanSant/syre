import type { ApiClientService } from '../../core/services/api-client.service';
import type { EpicFinal, EpicIntegration } from './epic.models';

/** The epic consolidator's REST API (internal/epic/epichttp). */
export class EpicApiService {
  constructor(private readonly api: ApiClientService) {}

  integration(epic: string): Promise<EpicIntegration> {
    return this.api.request(`/api/epics/${encodeURIComponent(epic)}/integration`);
  }

  /** Runs a failed final gate again (202). */
  retryGate(epic: string): Promise<EpicFinal> {
    return this.api.request(`/api/epics/${encodeURIComponent(epic)}/integration/gate`, { method: 'POST' });
  }
}
