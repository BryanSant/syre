import { describe, expect, it } from 'vitest';
import { resolutionRef, shownSyncs, syncLabel, syncTitle } from './epic-logic';
import type { EpicSync } from './epic.models';

const sync = (id: string, state: EpicSync['state'], extra: Partial<EpicSync> = {}): EpicSync => ({
  id,
  epic_id: 'e1',
  repo_id: 'r1',
  repo: 'app',
  branch: 'main',
  head: `${id}0000000000`,
  state,
  created_at: '',
  updated_at: '',
  ...extra,
});

describe('the default branch merged into an epic', () => {
  it('lists the newest heads first, leaving out superseded ones while others are there', () => {
    const syncs = [sync('a', 'merged'), sync('b', 'superseded'), sync('c', 'conflict'), sync('d', 'pending')];
    expect(shownSyncs(syncs).map((s) => s.id)).toEqual(['d', 'c', 'a']);
    expect(shownSyncs(syncs, 2).map((s) => s.id)).toEqual(['d', 'c']);
    expect(shownSyncs([sync('b', 'superseded')]).map((s) => s.id)).toEqual(['b']);
    expect(shownSyncs([])).toEqual([]);
  });

  it('says each state in words', () => {
    expect(syncLabel('pending')).toBe('fetching');
    expect(syncLabel('superseded')).toBe('skipped');
    expect(syncTitle(sync('c', 'conflict', { files: ['b.txt', 'c.txt'] }))).toBe('Conflicts in b.txt, c.txt');
    expect(syncTitle(sync('a', 'merged', { commit: '1234567890abcdef' }))).toBe('Merged into the integration branch at 1234567890ab');
    expect(syncTitle(sync('f', 'failed', { error: 'no machine has it' }))).toBe('no machine has it');
  });

  it('names a resolution issue by its sid when it is a child', () => {
    const children = [{ issue_id: 'uuid-1', sid: 'i7qk3m', ref: 'I7QK3M-fix', title: 'Fix', status: 'ready' }];
    expect(resolutionRef(children, 'uuid-1')).toBe('i7qk3m');
    expect(resolutionRef(children, 'uuid-2')).toBe('uuid-2');
  });
});
