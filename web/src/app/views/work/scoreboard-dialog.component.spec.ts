import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ScoreboardItem, StoryProject } from './live-work-logic';
import { ScoreboardDialogComponent } from './scoreboard-dialog.component';

const NOW = Date.parse('2026-12-03T16:50:00Z');

function sbItem(over: Partial<ScoreboardItem> & Pick<ScoreboardItem, 'id' | 'category' | 'title' | 'atMs'>): ScoreboardItem {
  return {
    key: `chat:${over.id}`,
    sid: `c-${over.id}`,
    kind: 'chat',
    detail: 'Completed task cleanly.',
    state: over.category === 'done' ? 'done' : over.category === 'idle' ? 'idle' : 'working',
    agent: 'claude',
    workerId: 'w1',
    machine: 'BocaMacMini.local',
    os: 'darwin',
    project: 'Syre',
    ...over,
  };
}

describe('ScoreboardDialogComponent', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('opens on the requested category, formats relative timestamps, switches tabs, and emits selected item', () => {
    const done15m = sbItem({
      id: 'd1',
      category: 'done',
      title: 'Adjust watermark opacity',
      atMs: NOW - 15 * 60_000,
      item: { id: 'd1' } as never,
    });
    const done13h = sbItem({
      id: 'd2',
      category: 'done',
      title: 'Audit tray heat dots',
      atMs: NOW - 13 * 3600_000,
    });
    const idle1 = sbItem({
      id: 'i1',
      category: 'idle',
      title: 'What WIP is in this repo?',
      atMs: NOW - 19 * 60_000,
    });

    const group: StoryProject = {
      key: 'p1',
      name: 'Syre (syre.dev)',
      headline: '',
      headlineByOrchestrator: false,
      bar: { done: 2, running: 0, needsYou: 0, queued: 0 },
      counts: { needsYou: 0, active: 0, queued: 0, idle: 1, done: 2 },
      scoreboard: { needsYou: [], active: [], queued: [], idle: [idle1], done: [done15m, done13h] },
      total: 2,
      summary: '',
      inFlight: [],
      queued: [],
      done: [],
      doneByWorker: {},
    };

    const fixture = TestBed.createComponent(ScoreboardDialogComponent);
    fixture.componentRef.setInput('group', group);
    fixture.componentRef.setInput('initialCategory', 'done');
    fixture.componentRef.setInput('now', NOW);
    const selected = vi.fn();
    fixture.componentInstance.selectItem.subscribe(selected);
    fixture.detectChanges();

    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="scoreboard-window"]')?.textContent?.trim()).toBe('Last 24 hours');
    expect(el.querySelector('[data-scoreboard-tab="done"]')?.getAttribute('aria-selected')).toBe('true');

    const ages = Array.from(el.querySelectorAll('[data-testid="scoreboard-age"]')).map((n) => n.textContent?.trim());
    expect(ages).toEqual(['15 min ago', '13 hours ago']);

    // Clicking a row with a WorkItem emits selectItem.
    (el.querySelector('[data-scoreboard-item="d1"]') as HTMLButtonElement).click();
    expect(selected).toHaveBeenCalledWith(done15m);

    // Switching to Idle shows the idle item; switching to Queued shows the empty state.
    (el.querySelector('[data-scoreboard-tab="idle"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(el.querySelectorAll('[data-scoreboard-item]').length).toBe(1);
    expect(el.querySelector('[data-testid="scoreboard-age"]')?.textContent?.trim()).toBe('19 min ago');

    (el.querySelector('[data-scoreboard-tab="queued"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="scoreboard-empty"]')?.textContent?.trim()).toBe('No queued items in the last 24 hours.');
  });
});
