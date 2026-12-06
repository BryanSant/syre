import { createMemo, createSignal, type Accessor, type Setter } from 'solid-js';
import type { SessionActivity } from '../models/activity.models';
import { activityKey, isNewerActivity } from './activity-logic';

/**
 * Live session activity (thinking / working / speaking / asking / blocked / queued / done /
 * error) from fleet.update kind "activity" and the GET /api/fleet snapshot. Reports are
 * rate-limited by syred and the hub; the newest report per session wins, so a slower
 * snapshot never reverts a live update. Sessions with no report yet have no entry here:
 * WorkStore falls back to a coarse state from the task or chat status.
 */
export class ActivityStore {
  /** Keyed "chat:<id>" / "task:<id>". */
  readonly byKey: Accessor<Record<string, SessionActivity>>;
  private readonly setByKey: Setter<Record<string, SessionActivity>>;

  readonly byChat: Accessor<Record<string, SessionActivity>>;
  readonly byTask: Accessor<Record<string, SessionActivity>>;

  constructor() {
    const [byKey, setByKey] = createSignal<Record<string, SessionActivity>>({});
    this.byKey = byKey;
    this.setByKey = setByKey;

    this.byChat = createMemo(() => {
      const out: Record<string, SessionActivity> = {};
      for (const a of Object.values(this.byKey())) if (a.chat_id) out[a.chat_id] = a;
      return out;
    });

    this.byTask = createMemo(() => {
      const out: Record<string, SessionActivity> = {};
      for (const a of Object.values(this.byKey())) if (a.task_id) out[a.task_id] = a;
      return out;
    });
  }

  forChat(chatId: string): SessionActivity | undefined {
    return this.byKey()[`chat:${chatId}`];
  }

  forTask(taskId: string): SessionActivity | undefined {
    return this.byKey()[`task:${taskId}`];
  }

  apply(a: SessionActivity): void {
    if (!a?.state || (!a.chat_id && !a.task_id)) return;
    const key = activityKey(a);
    this.setByKey((m) => {
      if (!isNewerActivity(m[key], a)) return m;
      return { ...m, [key]: a };
    });
  }

  applySnapshot(list: SessionActivity[]): void {
    if (!list?.length) return;
    this.setByKey((m) => {
      const next = { ...m };
      for (const a of list) {
        if (!a?.state || (!a.chat_id && !a.task_id)) continue;
        const key = activityKey(a);
        if (isNewerActivity(next[key], a)) next[key] = a;
      }
      return next;
    });
  }

  /** Drops a session (its chat was deleted). */
  forget(key: string): void {
    this.setByKey((m) => {
      if (!(key in m)) return m;
      const next = { ...m };
      delete next[key];
      return next;
    });
  }
}
