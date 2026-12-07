import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import { ScheduleDialog } from './ScheduleDialog';
import {
  MAINTENANCE_KINDS,
  type ScheduleView,
  type Verdict,
  changeOf,
  emptyForm,
  formOf,
  formatInterval,
  parseInterval,
  requestOf,
  runsOn,
  usedPercent,
  validateForm,
  verdictLabel,
  verdictTone,
} from './maintenance.models';

const schedule: ScheduleView = {
  id: 's1',
  sid: 'sc7qk3m',
  project_id: 'p1',
  project: 'Factory',
  kind: 'tls',
  subject: 'example.com:443',
  tls: { address: 'https://example.com', warn_days: 21, fail_days: 7 },
  interval_ms: 12 * 3_600_000,
  interval: '12h',
  enabled: true,
  next_due: '2026-12-07T12:00:00Z',
  count: 0,
  trips: 0,
  created_by: 'bryan',
  created_at: '2026-12-07T00:00:00Z',
  updated_at: '2026-12-07T00:00:00Z',
  what: 'tls example.com:443 / on the hub',
};

describe('maintenance intervals', () => {
  it('reads intervals as the hub does', () => {
    expect(parseInterval('90m')).toEqual({ ms: 90 * 60_000 });
    expect(parseInterval('6h')).toEqual({ ms: 6 * 3_600_000 });
    expect(parseInterval('7d')).toEqual({ ms: 7 * 86_400_000 });
    expect(parseInterval('1h30m')).toEqual({ ms: 90 * 60_000 });
    expect(parseInterval('30s')).toEqual({ error: 'Between 1m and 30d.' });
    expect(parseInterval('31d')).toEqual({ error: 'Between 1m and 30d.' });
    expect('error' in parseInterval('1.5d')).toBe(true);
    expect('error' in parseInterval('soon')).toBe(true);
  });

  it('writes intervals as the hub does, shortest first', () => {
    expect(formatInterval(7 * 86_400_000)).toBe('7d');
    expect(formatInterval(6 * 3_600_000)).toBe('6h');
    expect(formatInterval(90 * 60_000)).toBe('1h30m');
    expect(formatInterval(45 * 60_000)).toBe('45m');
  });
});

describe('maintenance form', () => {
  it('knows where each kind runs', () => {
    expect(MAINTENANCE_KINDS.map((k) => [k, runsOn(k)])).toEqual([
      ['disk', { hub: true, machine: true }],
      ['tls', { hub: true, machine: true }],
      ['backup', { hub: true, machine: false }],
      ['updates', { hub: false, machine: true }],
      ['drift', { hub: false, machine: true }],
    ]);
    expect(emptyForm('updates').machine).toBe('');
    expect(validateForm(emptyForm('updates')).machine).toContain('machine');
    expect(validateForm({ ...emptyForm('backup'), machine: 'w1', dir: '/var/backups' }).machine).toContain('hub');
  });

  it('checks thresholds, paths and addresses as the hub does', () => {
    expect(validateForm({ ...emptyForm('disk'), warnPercent: '96' }).warnPercent).toContain('above fail');
    expect(validateForm({ ...emptyForm('disk'), failPercent: '120' }).failPercent).toContain('between 0 and 100');
    expect(validateForm({ ...emptyForm('disk'), path: 'var/lib' }).path).toContain('absolute');
    expect(validateForm({ ...emptyForm('disk'), path: 'C:\\data' }).path).toBeUndefined();
    expect(validateForm({ ...emptyForm('disk'), warnFreeGiB: '5', failFreeGiB: '10' }).failFreeGiB).toContain('above warn');
    expect(validateForm(emptyForm('tls')).address).toBeDefined();
    expect(validateForm({ ...emptyForm('tls'), address: 'http://example.com' }).address).toBeDefined();
    expect(validateForm({ ...emptyForm('tls'), address: 'example.com:8443', warnDays: '5', failDays: '9' }).failDays).toContain('at most');
    expect(validateForm({ ...emptyForm('backup'), dir: '' }).dir).toBeDefined();
    expect(validateForm({ ...emptyForm('backup'), backupFrom: 'repo', repo: '' }).repo).toBeDefined();
    expect(validateForm({ ...emptyForm('drift'), machine: 'w1' })).toMatchObject({ driftRepo: expect.any(String), driftEnvironment: expect.any(String) });
    expect(validateForm({ ...emptyForm('disk'), interval: '2s' }).interval).toBeDefined();
    expect(validateForm(emptyForm('disk'))).toEqual({});
  });

  it('sends only the kind’s parameters, leaving empty thresholds to the hub’s defaults', () => {
    const f = { ...emptyForm('disk'), path: ' /var ', warnPercent: '80', interval: '30m', tls: 'ignored' };
    expect(requestOf('p1', f)).toEqual({ project: 'p1', kind: 'disk', enabled: true, interval: '30m', disk: { path: '/var', warn_percent: 80 } });
    const tls = { ...emptyForm('tls'), machine: 'w1', address: 'https://example.com' };
    expect(requestOf('p1', tls)).toEqual({ project: 'p1', kind: 'tls', enabled: true, machine: 'w1', tls: { address: 'https://example.com' } });
    expect(changeOf(formOf(schedule))).toEqual({
      machine: 'hub',
      enabled: true,
      interval: '12h',
      tls: { address: 'https://example.com', warn_days: 21, fail_days: 7 },
    });
  });

  it('names every verdict in words and tone, grey before the first run', () => {
    const vs: (Verdict | undefined)[] = [undefined, 'ok', 'warn', 'fail', 'error'];
    expect(vs.map(verdictTone)).toEqual(['muted', 'ok', 'waiting', 'bad', 'muted']);
    expect(verdictLabel(undefined)).toBe('not run yet');
    expect(usedPercent({ path: '/', total_bytes: 100, free_bytes: 25 })).toBe(75);
  });
});

describe('schedule dialog', () => {
  let container: AppContainer;
  let request: ReturnType<typeof vi.fn>;
  beforeEach(() => {
    container = createAppContainer({ hostWindow: null });
    request = vi.fn();
    vi.spyOn(container.api, 'request').mockImplementation(request as never);
  });
  afterEach(() => {
    container.dispose();
    vi.restoreAllMocks();
  });

  it('makes a disk check on the hub, and shows the hub’s refusal as it says it', async () => {
    const onClose = vi.fn();
    let calls = 0;
    request.mockImplementation(async (path: string, init?: RequestInit) => {
      if (path === '/api/maintenance' && init?.method === 'POST') {
        calls++;
        if (calls === 1) throw new Error('conflict: a disk check of / on the hub exists');
        return { ...schedule, kind: 'disk', tls: undefined, disk: { warn_percent: 85, fail_percent: 95 }, id: 's2', sid: 'sc8abcd' };
      }
      throw new Error('unexpected ' + path);
    });
    const { unmount } = render(() => (
      <AppContext value={container}>
        <ScheduleDialog projectId="p1" onClose={onClose} />
      </AppContext>
    ));
    const warn = await screen.findByTestId('maint-warnPercent');
    fireEvent.input(warn, { target: { value: '99' } });
    flush();
    screen.getByTestId('maint-save').click();
    expect((await screen.findByText(/above fail at 95%/)).textContent).toBeTruthy();
    expect(request).not.toHaveBeenCalled();

    fireEvent.input(warn, { target: { value: '80' } });
    flush();
    screen.getByTestId('maint-save').click();
    expect((await screen.findByTestId('maint-server-error')).textContent).toContain('conflict');
    const body = JSON.parse(String(request.mock.calls[0][1].body));
    expect(body).toEqual({ project: 'p1', kind: 'disk', enabled: true, disk: { warn_percent: 80 } });

    screen.getByTestId('maint-save').click();
    await waitFor(() => expect(onClose).toHaveBeenCalled());
    expect(container.maintenance.schedulesFor('p1').map((s) => s.sid)).toEqual(['sc8abcd']);
    unmount();
  });
});
