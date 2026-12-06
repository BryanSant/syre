import { Injectable, inject } from '@angular/core';
import { ApiClientService } from '../../core/services/api-client.service';
import { DecisionSummary } from './ship.models';

function summaryQuery(days: number, project?: string): string {
  const sp = new URLSearchParams({ days: String(days) });
  if (project) sp.set('project', project);
  return sp.toString();
}

/**
 * The Ship view's own reads: how people decided over a window. Review decisions are the
 * legacy core's, deploy approvals the deploy domain's; both are a person's routes.
 */
@Injectable({ providedIn: 'root' })
export class ShipApiService {
  private readonly api = inject(ApiClientService);

  /** Review's decisions on issues' work over the last `days` days. */
  reviewDecisions(days: number, project?: string): Promise<DecisionSummary> {
    return this.api.request(`/api/review-decisions?${summaryQuery(days, project)}`);
  }

  /** Deploy approvals over the last `days` days. */
  deployDecisions(days: number, project?: string): Promise<DecisionSummary> {
    return this.api.request(`/api/deploy-decisions?${summaryQuery(days, project)}`);
  }
}
