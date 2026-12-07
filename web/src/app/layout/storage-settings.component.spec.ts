import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ChatSession, StorageResponse, Task } from '../core/models/syre.models';
import { ApiClientService } from '../core/services/api-client.service';
import { FleetStore } from '../core/state/fleet.store';
import { OrchestratorStore } from '../core/state/orchestrator.store';
import { KeepToggleComponent } from '../features/control/keep-toggle.component';
import { compactedNote } from '../features/chat/transcript/chat-transcript.component';
import { StorageSettingsComponent } from './storage-settings.component';
import { formatBytes } from '../shared/machines/machine-specs';

function storage(over: Partial<StorageResponse> = {}): StorageResponse {
  const days = {
    detail_days: 30,
    fleet_days: 90,
    fleet_summary_days: 365,
    usage_days: 30,
    usage_daily_days: 365,
    metrics_days: 2,
    metrics_hourly_days: 30,
    artifact_runs: 10,
    pipeline_days: 90,
  };
  const b = { Min: 7, Max: 365 };
  return {
    stats: {
      path: '/var/lib/syre/syre.db',
      file_bytes: 50 * 1024 * 1024,
      wal_bytes: 4 * 1024 * 1024,
      free_bytes: 1024 * 1024,
      page_size: 4096,
      method: 'dbstat',
      auto_vacuum: 'incremental',
      measured_at: new Date().toISOString(),
      breakdown: [
        { kind: 'conversations', label: 'Conversations', bytes: 6 * 1024 * 1024, rows: 300 },
        { kind: 'session_detail', label: 'Session detail', bytes: 35 * 1024 * 1024, rows: 1000 },
        { kind: 'other', label: 'Other', bytes: 9 * 1024 * 1024, rows: 0 },
      ],
    },
    blobs: { available: true, dir: '/var/lib/syre/blobs', blobs: 3, bytes: 120 * 1024 * 1024, max_blob_bytes: 2048 * 1024 * 1024, measured_at: new Date().toISOString() },
    registry: { repositories: 2, tags: 1, manifests: 3, blobs: 9, bytes: 80 * 1024 * 1024 },
    blob_gc: { at: new Date().toISOString(), marked: 12, swept: 4, freed_bytes: 5 * 1024 * 1024, duration_ms: 3 },
    retention: days,
    defaults: days,
    bounds: {
      detail_days: b,
      fleet_days: b,
      fleet_summary_days: { Min: 30, Max: 3650 },
      usage_days: b,
      usage_daily_days: { Min: 30, Max: 3650 },
      metrics_days: { Min: 1, Max: 14 },
      metrics_hourly_days: { Min: 7, Max: 365 },
      artifact_runs: { Min: 1, Max: 1000 },
      pipeline_days: { Min: 7, Max: 3650 },
    },
    retention_text: ['Running work and work finished in the last 30 days keeps every detail.'],
    compaction: { running: false },
    ...over,
  };
}

describe('formatBytes', () => {
  it('formats sizes', () => {
    expect(formatBytes(512)).toBe('512 B');
    expect(formatBytes(1536)).toBe('1.5 KB');
    expect(formatBytes(54 * 1024 * 1024)).toBe('54.0 MB');
  });
});

describe('compactedNote', () => {
  it('is empty unless compacted and names both dates', () => {
    expect(compactedNote(null, null)).toBe('');
    const note = compactedNote('2026-11-24T12:00:00Z', '2026-10-25T12:00:00Z');
    expect(note).toContain('were compacted on');
    expect(note).toContain('from before');
    expect(note).toContain('conversation itself is kept');
  });
});

describe('StorageSettingsComponent', () => {
  let api: Record<string, ReturnType<typeof vi.fn>>;

  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    api = {
      getStorage: vi.fn(async () => storage()),
      compactNow: vi.fn(async () => ({ compaction: { running: true, step: 'chats', rows: 12, started_at: new Date().toISOString() } })),
      getCompaction: vi.fn(async () => {
        const done = { running: false, trigger: 'manual', rows: 2000, freed_bytes: 30 * 1024 * 1024, started_at: new Date().toISOString(), finished_at: new Date().toISOString(), duration_ms: 1500 };
        api['getStorage'].mockImplementation(async () => storage({ compaction: done }));
        return { compaction: done };
      }),
      setRetention: vi.fn(async (r) => storage({ retention: r })),
    };
    TestBed.configureTestingModule({ providers: [{ provide: ApiClientService, useValue: api }] });
  });

  afterEach(() => {
    vi.useRealTimers();
    TestBed.resetTestingModule();
  });

  async function setup() {
    const fixture = TestBed.createComponent(StorageSettingsComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return { fixture, cmp: fixture.componentInstance, root: fixture.nativeElement as HTMLElement };
  }

  it('shows size, breakdown and retention in plain words', async () => {
    const { root } = await setup();
    expect(root.querySelector('[data-testid="storage-total"]')?.textContent).toContain('54.0 MB');
    const kinds = Array.from(root.querySelectorAll('[data-testid="storage-breakdown"] li')).map((li) => li.getAttribute('data-kind'));
    expect(kinds).toEqual(['conversations', 'session_detail', 'other']);
    const conv = root.querySelector('[data-kind="conversations"]');
    expect(conv?.textContent).toContain('Conversations');
    const tip = (el: Element | null) => document.getElementById(el?.getAttribute('aria-describedby') ?? '')?.textContent ?? '';
    expect(tip(conv)).toContain('Compaction keeps these');
    expect(tip(root.querySelector('[data-kind="session_detail"]'))).toContain('Tool calls');
    expect(root.querySelector('[data-testid="storage-retention-text"]')?.textContent).toContain('30 days');
    const blobs = root.querySelector('[data-testid="storage-blobs"]')?.textContent ?? '';
    expect(blobs).toContain('120 MB');
    expect(blobs).toContain('3 blobs');
    expect(blobs).toContain('at most 2.0 GB');
    expect(root.querySelector('[data-testid="storage-registry"]')?.textContent).toContain('80.0 MB');
    expect(root.querySelector('[data-testid="storage-registry"]')?.textContent).toContain('2 repositories, 1 tag, 3 manifests');
    expect(root.querySelector('[data-testid="storage-blob-gc"]')?.textContent).toContain('12 in use, 4 unused blobs deleted (5.0 MB)');
  });

  it('runs Compact now, polls progress and re-measures when done', async () => {
    const { fixture, cmp, root } = await setup();
    await cmp.compactNow();
    fixture.detectChanges();
    expect(root.querySelector('[data-testid="compact-status"]')?.textContent).toContain('12 rows');
    expect((root.querySelector('[data-testid="compact-now"]') as HTMLButtonElement).disabled).toBe(true);
    await vi.advanceTimersByTimeAsync(1100);
    await fixture.whenStable();
    fixture.detectChanges();
    expect(api['getCompaction']).toHaveBeenCalled();
    expect(api['getStorage']).toHaveBeenLastCalledWith(true);
    expect(root.querySelector('[data-testid="compact-status"]')?.textContent).toContain('2000 rows compacted');
  });

  it('saves edited retention periods', async () => {
    const { cmp } = await setup();
    cmp.setDraft('detail_days', '60');
    await cmp.saveRetention();
    expect(api['setRetention']).toHaveBeenCalledWith(expect.objectContaining({ detail_days: 60, fleet_days: 90 }));
  });

  it('edits how many passed runs keep their artifacts, counted in runs', async () => {
    const { fixture, cmp, root } = await setup();
    (root.querySelector('[data-testid="storage-retention-edit"]') as HTMLDetailsElement).open = true;
    fixture.detectChanges();
    const input = root.querySelector('[data-testid="retention-artifact_runs"]') as HTMLInputElement;
    expect(input.closest('label')?.textContent).toContain('passed runs (1–1000)');
    cmp.setDraft('artifact_runs', '25');
    cmp.setDraft('pipeline_days', '30');
    await cmp.saveRetention();
    expect(api['setRetention']).toHaveBeenCalledWith(expect.objectContaining({ artifact_runs: 25, pipeline_days: 30 }));
  });
});

describe('KeepToggleComponent', () => {
  it('pins a chat and applies the result', async () => {
    const setKeep = vi.fn(async (_k: string, id: string, keep: boolean) => ({ chat: { id, keep } as ChatSession }));
    TestBed.configureTestingModule({ providers: [{ provide: ApiClientService, useValue: { setKeep } }] });
    const orch = TestBed.inject(OrchestratorStore);
    orch.sessions.set([{ id: 'c1', sid: 'c1', title: 'x', provider: 'p', model: 'm', created_at: '', updated_at: '', backend: 'agent' }]);
    const fixture = TestBed.createComponent(KeepToggleComponent);
    fixture.componentRef.setInput('kind', 'chat');
    fixture.componentRef.setInput('id', 'c1');
    fixture.detectChanges();
    const btn = (fixture.nativeElement as HTMLElement).querySelector('[data-testid="toggle-keep"]') as HTMLButtonElement;
    expect(btn.getAttribute('aria-pressed')).toBe('false');
    await fixture.componentInstance.toggle();
    expect(setKeep).toHaveBeenCalledWith('chat', 'c1', true);
    expect(orch.sessions()[0].keep).toBe(true);
    TestBed.resetTestingModule();
  });

  it('pins a task through the fleet store', async () => {
    const setKeep = vi.fn(async (_k: string, id: string, keep: boolean) => ({ task: { id, keep, status: 'completed' } as Task }));
    TestBed.configureTestingModule({ providers: [{ provide: ApiClientService, useValue: { setKeep } }] });
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertTask({ id: 't1', status: 'completed' } as Task);
    const fixture = TestBed.createComponent(KeepToggleComponent);
    fixture.componentRef.setInput('kind', 'task');
    fixture.componentRef.setInput('id', 't1');
    fixture.componentRef.setInput('keep', false);
    fixture.detectChanges();
    await fixture.componentInstance.toggle();
    expect(fleet.tasksById()['t1'].keep).toBe(true);
    TestBed.resetTestingModule();
  });
});
