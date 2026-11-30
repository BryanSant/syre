import { Injectable, inject, signal } from '@angular/core';
import {
  AdoptMode,
  AdoptObservedResult,
  ObservedAdoptUpdate,
  ReleaseChatResult,
} from '../models/control.models';
import { ApiClientService } from '../services/api-client.service';

const ADOPT_ELIGIBLE_AGENTS = new Set(['claude', 'codex', 'grok', 'agy', 'copilot', 'muse', 'mock']);

/** Whether an observed task's agent supports Adopt into a managed Syre Agent Chat. */
export function isAdoptEligibleAgent(agent: string | undefined): boolean {
  return !!agent && ADOPT_ELIGIBLE_AGENTS.has(agent.trim().toLowerCase());
}

/**
 * Shared state for observed-session Adopt (SYR-JN03G) and managed-chat Release
 * (SYR-HY0DX): armed "Adopt when idle" watches (hydrated from the hub and kept live over
 * fleet.update), cached release hints for Released banners, and completion notifications.
 */
@Injectable({ providedIn: 'root' })
export class SessionHandoffStore {
  private readonly api = inject(ApiClientService);

  /** Task IDs currently armed with "Adopt when idle" on the hub. */
  readonly pendingAdopts = signal<Record<string, boolean>>({});
  /** Most recent adopted completion pushed by the hub (for auto-switching an open tab). */
  readonly lastAdopted = signal<ObservedAdoptUpdate | null>(null);
  /** Cached release hints keyed by chat ID (also survives page reload via GET release-hint). */
  readonly releaseHints = signal<Record<string, ReleaseChatResult>>({});

  private readonly hintLoading = new Set<string>();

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
      this.pendingAdopts.set(next);
    } catch {
      // non-fatal; live updates still arrive over the socket
    }
  }

  applyAdoptUpdate(update: ObservedAdoptUpdate): void {
    if (!update?.task_id) return;
    if (update.state === 'waiting') {
      this.pendingAdopts.update((m) => ({ ...m, [update.task_id]: true }));
      return;
    }
    this.pendingAdopts.update((m) => {
      if (!m[update.task_id]) return m;
      const copy = { ...m };
      delete copy[update.task_id];
      return copy;
    });
    if (update.state === 'adopted' && (update.chat_sid || update.chat_id)) {
      this.lastAdopted.set(update);
    }
  }

  async adopt(taskId: string, mode: AdoptMode = 'auto'): Promise<AdoptObservedResult> {
    const res = await this.api.adoptObservedTask(taskId, mode);
    if (res.state === 'waiting') {
      this.pendingAdopts.update((m) => ({ ...m, [taskId]: true }));
    } else if (res.state === 'adopted') {
      this.pendingAdopts.update((m) => {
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
    this.pendingAdopts.update((m) => {
      if (!m[taskId]) return m;
      const copy = { ...m };
      delete copy[taskId];
      return copy;
    });
  }

  async release(chatId: string, force = false): Promise<ReleaseChatResult> {
    const res = await this.api.releaseChat(chatId, force);
    if (res.ok) {
      this.releaseHints.update((m) => ({ ...m, [chatId]: res }));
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
        this.releaseHints.update((m) => ({ ...m, [chatId]: res }));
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
      this.releaseHints.update((m) => {
        if (!m[chatId]) return m;
        const copy = { ...m };
        delete copy[chatId];
        return copy;
      });
    }
    return res;
  }
}
