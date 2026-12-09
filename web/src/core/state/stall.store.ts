import { createMemo, createSignal, type Accessor, type Setter } from 'solid-js';
import type { SessionStall } from '../models/activity.models';
import { LocalWrites, mergeFresh } from './local-writes';

/**
 * Stall records of agent sessions (docs/design/stall-handling.md), keyed by chat id, from
 * fleet.update kind "stall" / "stall_deleted" and the GET /api/fleet snapshot. The hub
 * broadcasts state changes only: the quiet duration is computed from quiet_since.
 */
export class StallStore {
  readonly byChat: Accessor<Record<string, SessionStall>>;
  private readonly setByChat: Setter<Record<string, SessionStall>>;

  /** The clock the quiet time runs on: ticks every 15 s once a record arrived. */
  readonly now: Accessor<number>;
  private readonly setNow: Setter<number>;
  private timer: ReturnType<typeof setInterval> | null = null;
  /** Pushes by chat id, so a snapshot in flight neither wipes nor resurrects them. */
  private readonly writes = new LocalWrites();

  readonly byTask: Accessor<Record<string, SessionStall>>;
  readonly byIssue: Accessor<Record<string, SessionStall>>;

  constructor() {
    const [byChat, setByChat] = createSignal<Record<string, SessionStall>>({});
    this.byChat = byChat;
    this.setByChat = setByChat;
    const [now, setNow] = createSignal(Date.now());
    this.now = now;
    this.setNow = setNow;

    this.byTask = createMemo(() => {
      const out: Record<string, SessionStall> = {};
      for (const s of Object.values(this.byChat())) if (s.task_id) out[s.task_id] = s;
      return out;
    });

    this.byIssue = createMemo(() => {
      const out: Record<string, SessionStall> = {};
      for (const s of Object.values(this.byChat())) {
        if (!s.issue_id) continue;
        const prev = out[s.issue_id];
        if (!prev || s.at > prev.at) out[s.issue_id] = s;
      }
      return out;
    });
  }

  /** Runs the clock while there is a record to time, and stops it when the last one goes. */
  private syncClock(records: Record<string, SessionStall>): void {
    if (!Object.keys(records).length) {
      this.dispose();
      return;
    }
    this.setNow(Date.now());
    if (this.timer || typeof setInterval !== 'function') return;
    this.timer = setInterval(() => this.setNow(Date.now()), 15_000);
  }

  dispose(): void {
    if (this.timer) {
      clearInterval(this.timer);
      this.timer = null;
    }
  }

  forChat(chatId: string): SessionStall | undefined {
    return this.byChat()[chatId];
  }

  forTask(taskId: string): SessionStall | undefined {
    return this.byTask()[taskId];
  }

  apply(s: SessionStall): void {
    if (!s?.chat_id || !s.state) return;
    this.writes.touch(s.chat_id);
    this.syncClock(this.setByChat((m) => ({ ...m, [s.chat_id as string]: s })));
  }

  /** Where pushes stand before a snapshot is requested (pass it to applySnapshot). */
  mark(): number {
    return this.writes.mark();
  }

  /** A fleet snapshot's stalls; a push since mark (a newer stall, or one cleared) wins. */
  applySnapshot(list: SessionStall[] | undefined, mark: number): void {
    const server = (list ?? []).filter((s) => s?.chat_id && s.state);
    const fresh = this.writes.since(mark);
    this.syncClock(
      this.setByChat((cur) => {
        const merged = mergeFresh(server, Object.values(cur), (s) => s.chat_id as string, fresh);
        return Object.fromEntries(merged.map((s) => [s.chat_id as string, s]));
      }),
    );
  }

  forget(chatId: string): void {
    this.writes.touch(chatId);
    this.syncClock(
      this.setByChat((m) => {
        if (!(chatId in m)) return m;
        const next = { ...m };
        delete next[chatId];
        return next;
      }),
    );
  }
}
