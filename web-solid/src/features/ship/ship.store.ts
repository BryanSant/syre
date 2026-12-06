import { writableSignal } from '../../core/state/orchestrator.store';
import type { DeployStore } from '../deploy/deploy.store';
import type { IncidentStore } from '../incident/incident.store';
import type { ShipApiService } from './ship-api.service';
import { DECISION_WINDOW_DAYS, type DecisionSummary, RECENT_DEPLOYS } from './ship.models';

/** A burst of deploy or review updates reloads the decision summaries once. */
export const SUMMARY_DEBOUNCE_MS = 3000;

/**
 * The Ship view's loading: every project's environments, then the recent deploys and open
 * incidents of those that have any (held by the deploy and incident stores, which
 * fleet.update keeps live), and the decision timing summaries, reloaded when a deploy or a
 * review changes while the view is open.
 */
export class ShipStore {
  /** null: not read (or the hub has no such summary): the line leaves it out. */
  readonly reviewSummary = writableSignal<DecisionSummary | null>(null);
  readonly deploySummary = writableSignal<DecisionSummary | null>(null);
  /** The first load finished (an empty view then says so instead of waiting). */
  readonly loaded = writableSignal(false);

  private watchers = 0;
  private timer: ReturnType<typeof setTimeout> | null = null;

  constructor(
    private readonly api: ShipApiService,
    private readonly deploys: DeployStore,
    private readonly incidents: IncidentStore,
  ) {}

  dispose(): void {
    if (this.timer) {
      clearTimeout(this.timer);
      this.timer = null;
    }
  }

  /** Loads the projects' environments, and the deploys and incidents of those that have any. */
  async load(projectIds: readonly string[]): Promise<void> {
    await Promise.all(projectIds.map((id) => this.deploys.loadEnvironments(id)));
    const shipping = projectIds.filter((id) => this.deploys.environmentsFor(id).length > 0);
    await Promise.all(shipping.flatMap((id) => [this.deploys.loadDeploys(id, RECENT_DEPLOYS), this.incidents.loadOpen(id)]));
    this.loaded.set(true);
  }

  /** Reads both summaries; one the hub does not answer is left out of the line. */
  async loadSummaries(): Promise<void> {
    const [review, deploy] = await Promise.allSettled([
      this.api.reviewDecisions(DECISION_WINDOW_DAYS),
      this.api.deployDecisions(DECISION_WINDOW_DAYS),
    ]);
    this.reviewSummary.set(review.status === 'fulfilled' ? review.value : null);
    this.deploySummary.set(deploy.status === 'fulfilled' ? deploy.value : null);
  }

  /** The view is open: summaries follow decisions until the returned stop is called. */
  watch(): () => void {
    this.watchers++;
    let stopped = false;
    return () => {
      if (stopped) return;
      stopped = true;
      this.watchers--;
      if (this.watchers === 0 && this.timer) {
        clearTimeout(this.timer);
        this.timer = null;
      }
    };
  }

  /** A deploy or a review changed (fleet.update): reload the summaries soon, if the view is open. */
  decisionsChanged(): void {
    if (this.watchers === 0) return;
    if (this.timer) clearTimeout(this.timer);
    this.timer = setTimeout(() => {
      this.timer = null;
      void this.loadSummaries();
    }, SUMMARY_DEBOUNCE_MS);
  }
}
