import { flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import type { SessionStall } from '../models/activity.models';
import type { Hold } from '../models/control.models';
import type { QuestionView } from '../models/question.models';
import type { ApiClientService } from '../services/api-client.service';
import { ControlStore } from './control.store';
import { LocalWrites, mergeFresh } from './local-writes';
import { QuestionsStore } from './questions.store';
import { StallStore } from './stall.store';

/** A request the test answers once it has made its pushes. */
function deferred<T>(): { promise: Promise<T>; resolve: (v: T) => void } {
  let resolve!: (v: T) => void;
  const promise = new Promise<T>((r) => (resolve = r));
  return { promise, resolve };
}

describe('mergeFresh', () => {
  it('takes the hub list, keeping local writes made after the mark', () => {
    const w = new LocalWrites();
    const mark = w.mark();
    w.touch('b');
    w.touch('c');
    w.touch('d');
    const server = [{ id: 'a', v: 1 }, { id: 'b', v: 1 }, { id: 'd', v: 1 }];
    const local = [{ id: 'b', v: 2 }, { id: 'c', v: 2 }, { id: 'gone', v: 0 }];
    // b edited locally, c added locally, d removed locally, gone was removed on the hub.
    expect(mergeFresh(server, local, (x) => x.id, w.since(mark))).toEqual([
      { id: 'a', v: 1 },
      { id: 'b', v: 2 },
      { id: 'c', v: 2 },
    ]);
  });
});

describe('reloads keep pushes that arrived while they were in flight (F6)', () => {
  it('ControlStore.loadHolds keeps a pushed hold and a pushed release', async () => {
    const req = deferred<{ holds: Hold[] }>();
    const store = new ControlStore({ listHolds: () => req.promise } as unknown as ApiClientService);
    const hold = (id: string, released_at?: string) => ({ id, created_at: '2026-11-23T10:00:00Z', released_at }) as unknown as Hold;
    store.applyHold(hold('released-now'));
    const pending = store.loadHolds();
    store.applyHold(hold('new'));
    store.applyHold(hold('released-now', '2026-11-23T10:01:00Z'));
    req.resolve({ holds: [hold('old'), hold('released-now')] });
    await pending;
    flush();
    expect(store.holds().map((h) => h.id).sort()).toEqual(['new', 'old']);
  });

  it('StallStore.applySnapshot keeps a stall pushed or cleared after the mark', () => {
    const store = new StallStore();
    const stall = (chat_id: string, state = 'quiet') => ({ chat_id, state, at: '2026-11-23T10:00:00Z' }) as unknown as SessionStall;
    store.apply(stall('cleared-now'));
    const mark = store.mark();
    store.apply(stall('pushed'));
    store.forget('cleared-now');
    store.applySnapshot([stall('listed'), stall('cleared-now')], mark);
    flush();
    expect(Object.keys(store.byChat()).sort()).toEqual(['listed', 'pushed']);
    store.dispose();
  });

  it('QuestionsStore.load keeps a question pushed while it was in flight', async () => {
    const req = deferred<{ questions: QuestionView[] }>();
    const store = new QuestionsStore({ listQuestions: () => req.promise } as unknown as ApiClientService);
    const q = (id: string) => ({ id, status: 'pending', ask_count: 1, created_at: '2026-11-23T10:00:00Z', updated_at: '2026-11-23T10:00:00Z' }) as unknown as QuestionView;
    const pending = store.load();
    store.apply(q('pushed'));
    req.resolve({ questions: [q('listed')] });
    await pending;
    flush();
    expect(Object.keys(store.byId()).sort()).toEqual(['listed', 'pushed']);
    store.dispose();
  });

  it('StallStore stops its clock when the last stall goes', () => {
    vi.useFakeTimers();
    try {
      const store = new StallStore();
      store.apply({ chat_id: 'c', state: 'quiet', at: '2026-11-23T10:00:00Z' } as unknown as SessionStall);
      expect(vi.getTimerCount()).toBe(1);
      store.forget('c');
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });
});
