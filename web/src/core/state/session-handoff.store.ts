import { createSignal, type Accessor, type Setter } from 'solid-js';
import type {
  AdoptMode,
  AdoptObservedResult,
  ObservedAdoptUpdate,
  ReleaseChatResult,
} from '../models/control.models';
import type { ApiClientService } from '../services/api-client.service';

const ADOPT_ELIGIBLE_AGENTS = new Set(['claude', 'codex', 'grok', 'agy', 'copilot', 'muse', 'opencode', 'kiro', 'pi', 'mock']);

/** Whether an observed task's agent supports Adopt into a managed Syre Agent Chat. */
export function isAdoptEligibleAgent(agent: string | undefined): boolean {
  return !!agent && ADOPT_ELIGIBLE_AGENTS.has(agent.trim().toLowerCase());
}

/**
 * Shared state for observed-session Adopt (SYR-JN03G) and managed-chat Release
 * (SYR-HY0DX): armed "Adopt when idle" watches (hydrated from the hub and kept live over
 * fleet.update), cached release hints for Released banners, and completion notifications.
 */
export class SessionHandoffStore {
  /** Task IDs currently armed with "Adopt when idle" on the hub. */
  readonly pendingAdopts: Accessor<Record<string, boolean>>;
  private readonly setPendingAdopts: Setter<Record<string, boolean>>;
  /** Most recent adopted completion pushed by the hub (for auto-switching an open tab). */
  readonly lastAdopted: Accessor<ObservedAdoptUpdate | null>;
  private readonly setLastAdopted: Setter<ObservedAdoptUpdate | null>;
  /** Cached release hints keyed by chat ID (also survives page reload via GET release-hint). */
  readonly releaseHints: Accessor<Record<string, ReleaseChatResult>>;
  private readonly setReleaseHints: Setter<Record<string, ReleaseChatResult>>;

  private readonly hintLoading = new Set<string>();

  constructor(private readonly api: ApiClientService) {
    const [pendingAdopts, setPendingAdopts] = createSignal<Record<string, boolean>>({});
    this.pendingAdopts = pendingAdopts;
    this.setPendingAdopts = setPendingAdopts;
    const [lastAdopted, setLastAdopted] = createSignal<ObservedAdoptUpdate | null>(null);
    this.lastAdopted = lastAdopted;
    this.setLastAdopted = setLastAdopted;
    const [releaseHints, setReleaseHints] = createSignal<Record<string, ReleaseChatResult>>({});
    this.releaseHints = releaseHints;
    this.setReleaseHints = setReleaseHints;
  }

  isWaitingAdopt(taskId: string): boolean {
    return !!this.pendingAdopts()[taskId];
  }

  releaseHint(chatId: string): ReleaseChatResult | null {
    return this.releaseHints()[chatId] ?? null;
  }

  async loadPendingAdopts(): Promise<void> {
    try {
      const res = await this.api.listPendingAdopts();
      const next: Record<string, boolean> = {};
      for (const id of res.task_ids ?? []) next[id] = true;
      this.setPendingAdopts(next);
    } catch {
      // non-fatal; live updates still arrive over the socket
    }
  }

  applyAdoptUpdate(update: ObservedAdoptUpdate): void {
    if (!update?.task_id) return;
    if (update.state === 'waiting') {
      this.setPendingAdopts((m) => ({ ...m, [update.task_id]: true }));
      return;
    }
    this.setPendingAdopts((m) => {
      if (!m[update.task_id]) return m;
      const copy = { ...m };
      delete copy[update.task_id];
      return copy;
    });
    if (update.state === 'adopted' && (update.chat_sid || update.chat_id)) {
      this.setLastAdopted(update);
    }
  }

  async adopt(taskId: string, mode: AdoptMode = 'auto'): Promise<AdoptObservedResult> {
    const res = await this.api.adoptObservedTask(taskId, mode);
    if (res.state === 'waiting') {
      this.setPendingAdopts((m) => ({ ...m, [taskId]: true }));
    } else if (res.state === 'adopted') {
      this.setPendingAdopts((m) => {
        if (!m[taskId]) return m;
        const copy = { ...m };
        delete copy[taskId];
        return copy;
      });
    }
    return res;
  }

  async cancelPendingAdopt(taskId: string): Promise<void> {
    await this.api.cancelPendingAdopt(taskId);
    this.setPendingAdopts((m) => {
      if (!m[taskId]) return m;
      const copy = { ...m };
      delete copy[taskId];
      return copy;
    });
  }

  async release(chatId: string, force = false): Promise<ReleaseChatResult> {
    const res = await this.api.releaseChat(chatId, force);
    if (res.ok) {
      this.setReleaseHints((m) => ({ ...m, [chatId]: res }));
    }
    return res;
  }

  async ensureReleaseHint(chatId: string): Promise<ReleaseChatResult | null> {
    const existing = this.releaseHints()[chatId];
    if (existing) return existing;
    if (this.hintLoading.has(chatId)) return null;
    this.hintLoading.add(chatId);
    try {
      const res = await this.api.chatReleaseHint(chatId);
      if (res.ok) {
        this.setReleaseHints((m) => ({ ...m, [chatId]: res }));
        return res;
      }
      return null;
    } catch {
      return null;
    } finally {
      this.hintLoading.delete(chatId);
    }
  }

  async readopt(chatId: string, mode: 'auto' | 'interrupt' = 'auto'): Promise<AdoptObservedResult> {
    const res = await this.api.readoptChat(chatId, mode);
    if (res.ok && res.state === 'adopted') {
      this.setReleaseHints((m) => {
        if (!m[chatId]) return m;
        const copy = { ...m };
        delete copy[chatId];
        return copy;
      });
    }
    return res;
  }
}
