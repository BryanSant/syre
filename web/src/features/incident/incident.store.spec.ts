import { flush } from 'solid-js';
import { describe, expect, it } from 'vitest';
import type { IncidentApiService } from './incident-api.service';
import type { IncidentView } from './incident.models';
import { IncidentStore } from './incident.store';

function incident(id: string, over: Partial<IncidentView> = {}): IncidentView {
  return {
    id,
    sid: `nc${id}`,
    fingerprint: id,
    project_id: 'p1',
    environment_id: 'e1',
    environment: 'staging',
    service: 'api',
    kind: 'health',
    state: 'open',
    count: 1,
    opens: 1,
    detail: '',
    interval_ms: 30000,
    decision: 'filed',
    first_seen: '2026-12-06T10:00:00Z',
    last_seen: '2026-12-06T10:00:00Z',
    opened_at: '2026-12-06T10:00:00Z',
    updated_at: '2026-12-06T10:00:00Z',
    project: 'Factory',
    ...over,
  } as IncidentView;
}

describe('IncidentStore.loadOpen', () => {
  it('keeps an incident pushed while the list was in flight, and one resolved meanwhile gone', async () => {
    let answer!: (list: IncidentView[]) => void;
    const api = {
      list: () => new Promise<IncidentView[]>((resolve) => (answer = resolve)),
    } as unknown as IncidentApiService;
    const store = new IncidentStore(api);

    const loading = store.loadOpen('p1');
    store.apply(incident('new')); // opened after the hub read its list
    store.apply(incident('old', { state: 'resolved' })); // resolved after the hub read its list
    answer([incident('old')]);
    await loading;
    flush();

    expect(store.openFor('p1').map((i) => i.id)).toEqual(['new']);
  });
});
