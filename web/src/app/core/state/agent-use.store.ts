import { Injectable, inject, signal } from '@angular/core';
import { ApiClientService } from '../services/api-client.service';
import { PREFERRED_AGENTS } from './fleet.store';

/** How often the counts are read again: the footer must not reshuffle under the cursor. */
export const AGENT_USE_REFRESH_MS = 10 * 60_000;

/**
 * How often each agent ran through Syre in the last 14 days, across the fleet (sessions
 * started plus agent-chat turns; GET /api/usage/agents). The footer orders agents by it
 * (SYR-EJN4F). Read on start and every 10 minutes, never per turn.
 */
@Injectable({ providedIn: 'root' })
export class AgentUseStore {
  private readonly api = inject(ApiClientService);
  readonly counts = signal<Record<string, number>>({});
  private timer: ReturnType<typeof setInterval> | null = null;

  /** Loads now and keeps the counts fresh; later calls do nothing. */
  start(): void {
    if (this.timer) return;
    void this.load();
    this.timer = setInterval(() => void this.load(), AGENT_USE_REFRESH_MS);
  }

  async load(): Promise<void> {
    try {
      const r = await this.api.getAgentUse();
      this.counts.set(r.counts ?? {});
    } catch {
      // keep the last counts: the order stays put
    }
  }
}

/**
 * Agents ranked most used first; ties and agents never used keep PREFERRED_AGENTS order,
 * then the name (pure, for tests). Returns each agent's rank, lower first.
 */
export function agentRanks(
  agents: Iterable<string>,
  counts: Record<string, number>,
): Map<string, number> {
  const pref = (a: string) => {
    const i = PREFERRED_AGENTS.indexOf(a);
    return i === -1 ? PREFERRED_AGENTS.length : i;
  };
  const list = [...new Set(agents)].sort(
    (a, b) => (counts[b] ?? 0) - (counts[a] ?? 0) || pref(a) - pref(b) || a.localeCompare(b),
  );
  return new Map(list.map((a, i) => [a, i]));
}
