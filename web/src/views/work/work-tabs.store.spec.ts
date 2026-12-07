import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import type { FileViewRequest } from '../../shared/file-viewer/file-view-model';
import { WORK_TABS_KEY, WorkTabsStore, tabId } from './work-tabs.store';

const FILE: FileViewRequest = {
  source: { scope: 'chats', id: 'c1' },
  path: '/r/a.ts',
  mode: 'diff',
};

describe('WorkTabsStore (SYR-48ZVG)', () => {
  const stores: WorkTabsStore[] = [];
  const make = () => {
    const s = new WorkTabsStore();
    stores.push(s);
    return s;
  };

  beforeEach(() => localStorage.clear());
  afterEach(() => {
    stores.splice(0).forEach((s) => s.dispose());
    localStorage.clear();
  });

  it('keeps sessions, utility terminals, and docked files in order, once each, and saves them', () => {
    const store = make();
    store.add('t1');
    store.addTerminal('sh1');
    store.addTerminal('sh1');
    store.addFile('k1', FILE);
    store.addFile('k1', FILE);
    store.add('t1');
    flush();
    expect(store.tabs().map((t) => t.kind)).toEqual(['session', 'terminal', 'file']);
    expect(store.ids()).toEqual(['t1', 'sh1']);
    expect(store.file('k1')).toEqual(FILE);
    expect(JSON.parse(localStorage.getItem(WORK_TABS_KEY)!)).toHaveLength(3);
  });

  it('closing returns the neighbour to select', () => {
    const store = make();
    store.add('t1');
    store.addTerminal('sh1');
    store.addFile('k1', FILE);
    expect(store.closeTab('k1')).toEqual({ kind: 'terminal', id: 'sh1' });
    expect(store.close('sh1')).toBe('t1');
    expect(store.close('t1')).toBe('');
  });

  it('prunes file tabs with their session, keeping those with no session', () => {
    const store = make();
    store.add('t1');
    store.addTerminal('sh1');
    store.addFile('k1', FILE);
    store.addFile('k2', { ...FILE, source: null });
    store.prune((id) => id === 't1' || id === 'sh1');
    flush();
    expect(store.tabs().map(tabId)).toEqual(['t1', 'sh1', 'k2']);
  });

  it('replaces an open session tab in place without duplicating', () => {
    const store = make();
    store.add('t1');
    store.add('t2');
    store.add('t3');
    store.replace('t2', 't-new');
    flush();
    expect(store.ids()).toEqual(['t1', 't-new', 't3']);
  });

  it('ignores malformed saved tabs', () => {
    localStorage.setItem(
      WORK_TABS_KEY,
      JSON.stringify([{ kind: 'file', key: 'x' }, { kind: 'session', id: 't9' }, 'junk']),
    );
    expect(make().tabs()).toEqual([{ kind: 'session', id: 't9' }]);
  });
});
