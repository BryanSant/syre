import { flush } from 'solid-js';
import { describe, expect, it, vi } from 'vitest';
import type { Issue } from '../models/syre.models';
import type { ApiClientService } from '../services/api-client.service';
import { IssueStore } from './issue.store';

function issue(id: string, title = id): Issue {
  return {
    id,
    sid: `s-${id}`,
    project_id: 'p',
    kind: 'feature',
    title,
    acceptance: [],
    labels: [],
    priority: 'P2',
    status: 'ready',
    created_at: '',
    updated_at: '',
  } as unknown as Issue;
}

function storeWith(listIssues: () => Promise<unknown>): IssueStore {
  return new IssueStore({ listIssues } as unknown as ApiClientService);
}

describe('IssueStore.load', () => {
  it('drops a row the hub no longer has', async () => {
    const store = storeWith(async () => ({ issues: [issue('a')], edges: [], digests: [] }));
    store.upsert(issue('gone'));
    await store.load();
    flush();
    expect(store.issues().map((i) => i.id)).toEqual(['a']);
  });

  it('keeps writes made while the list was in flight: an edit stays, a removal stays removed (F3)', async () => {
    let release!: (v: unknown) => void;
    const store = storeWith(vi.fn().mockReturnValueOnce(Promise.resolve({ issues: [issue('a'), issue('b')], edges: [], digests: [] })).mockReturnValueOnce(new Promise((r) => (release = r))));
    await store.load();
    const pending = store.load();
    store.remove('a');
    store.upsert(issue('b', 'edited'));
    store.upsert(issue('c'));
    release({ issues: [issue('a'), issue('b')], edges: [], digests: [] });
    await pending;
    flush();
    expect(store.issues().map((i) => [i.id, i.title])).toEqual([
      ['b', 'edited'],
      ['c', 'c'],
    ]);
  });
});
