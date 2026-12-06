import { Injectable, computed, signal } from '@angular/core';
import { SessionStall } from '../models/activity.models';

/**
 * Stall records of agent sessions (docs/design/stall-handling.md), keyed by chat id, from
 * fleet.update kind "stall" / "stall_deleted" and the GET /api/fleet snapshot. The hub
 * broadcasts state changes only: the quiet duration is computed from quiet_since.
 */
@Injectable({ providedIn: 'root' })
export class StallStore {
  readonly byChat = signal<Record<string, SessionStall>>({});

  /** The clock the quiet time runs on: ticks every 15 s once a record arrived. */
  readonly now = signal(Date.now());
  private ticking = false;

  private tick(): void {
    this.now.set(Date.now());
    if (this.ticking || typeof setInterval !== 'function') return;
    this.ticking = true;
    setInterval(() => this.now.set(Date.now()), 15_000);
  }

  readonly byTask = computed(() => {
    const out: Record<string, SessionStall> = {};
    for (const s of Object.values(this.byChat())) if (s.task_id) out[s.task_id] = s;
    return out;
  });

  readonly byIssue = computed(() => {
    const out: Record<string, SessionStall> = {};
    for (const s of Object.values(this.byChat())) {
      if (!s.issue_id) continue;
      const prev = out[s.issue_id];
      if (!prev || s.at > prev.at) out[s.issue_id] = s;
    }
    return out;
  });

  forChat(chatId: string): SessionStall | undefined {
    return this.byChat()[chatId];
  }

  forTask(taskId: string): SessionStall | undefined {
    return this.byTask()[taskId];
  }

  apply(s: SessionStall): void {
    if (!s?.chat_id || !s.state) return;
    this.byChat.update((m) => ({ ...m, [s.chat_id as string]: s }));
    this.tick();
  }

  applySnapshot(list: SessionStall[] | undefined): void {
    const next: Record<string, SessionStall> = {};
    for (const s of list ?? []) if (s?.chat_id && s.state) next[s.chat_id] = s;
    this.byChat.set(next);
    if (Object.keys(next).length) this.tick();
  }

  forget(chatId: string): void {
    if (!(chatId in this.byChat())) return;
    this.byChat.update((m) => {
      const next = { ...m };
      delete next[chatId];
      return next;
    });
  }
}
