import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import type { FileViewRequest } from '../../shared/file-viewer/file-view-model';
import { COMMAND_TABS_KEY, COMMAND_TABS_KEY_V1, CommandTabsStore, tabId } from './command-tabs.store';

const FILE: FileViewRequest = {
  source: { scope: 'chats', id: 'c1' },
  path: '/r/a.ts',
  mode: 'diff',
};

describe('CommandTabsStore (SYR-48ZVG)', () => {
  beforeEach(() => localStorage.clear());
  afterEach(() => {
    TestBed.resetTestingModule();
    localStorage.clear();
  });

  it('migrates the v1 list of session ids', () => {
    localStorage.setItem(COMMAND_TABS_KEY_V1, JSON.stringify(['t1', 'c2']));
    const store = TestBed.inject(CommandTabsStore);
    expect(store.tabs()).toEqual([
      { kind: 'session', id: 't1' },
      { kind: 'session', id: 'c2' },
    ]);
    expect(store.ids()).toEqual(['t1', 'c2']);
  });

  it('keeps sessions, utility terminals, and docked files in order, once each, and saves them', () => {
    const store = TestBed.inject(CommandTabsStore);
    store.add('t1');
    store.addTerminal('sh1');
    store.addTerminal('sh1');
    store.addFile('k1', FILE);
    store.addFile('k1', FILE);
    store.add('t1');
    expect(store.tabs().map((t) => t.kind)).toEqual(['session', 'terminal', 'file']);
    expect(store.ids()).toEqual(['t1', 'sh1']);
    expect(store.file('k1')).toEqual(FILE);
    TestBed.tick();
    expect(JSON.parse(localStorage.getItem(COMMAND_TABS_KEY)!)).toHaveLength(3);
  });

  it('closing returns the neighbour to select', () => {
    const store = TestBed.inject(CommandTabsStore);
    store.add('t1');
    store.addTerminal('sh1');
    store.addFile('k1', FILE);
    expect(store.closeTab('k1')).toEqual({ kind: 'terminal', id: 'sh1' });
    expect(store.close('sh1')).toBe('t1');
    expect(store.close('t1')).toBe('');
  });

  it('prunes file tabs with their session, keeping those with no session', () => {
    const store = TestBed.inject(CommandTabsStore);
    store.add('t1');
    store.addTerminal('sh1');
    store.addFile('k1', FILE);
    store.addFile('k2', { ...FILE, source: null });
    store.prune((id) => id === 't1' || id === 'sh1');
    expect(store.tabs().map(tabId)).toEqual(['t1', 'sh1', 'k2']);
  });

  it('ignores malformed saved tabs', () => {
    localStorage.setItem(
      COMMAND_TABS_KEY,
      JSON.stringify([{ kind: 'file', key: 'x' }, { kind: 'session', id: 't9' }, 'junk']),
    );
    expect(TestBed.inject(CommandTabsStore).tabs()).toEqual([{ kind: 'session', id: 't9' }]);
  });
});
