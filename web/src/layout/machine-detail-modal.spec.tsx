import { render, screen } from '@solidjs/testing-library';
import { flush } from 'solid-js';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../core/app-context';
import type { Worker } from '../core/models/syre.models';
import { MachineDetailModal } from './MachineDetailModal';

describe('MachineDetailModal', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('keeps "last seen" current while it stays open', async () => {
    vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'] });
    vi.setSystemTime(new Date('2026-12-01T00:00:00Z'));
    const app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.api, 'request').mockRejectedValue(new Error('not in this test'));
    const worker: Worker = {
      id: 'w1',
      sid: 'mw1',
      name: 'box',
      host_group: '',
      os: 'linux',
      arch: 'amd64',
      isolation: 'host',
      permission_mode: 'sandboxed',
      tags: {},
      status: 'online',
      agents: [],
      last_seen_at: '2026-12-01T00:00:00Z',
    };
    const { unmount } = render(() => (
      <AppContext value={app}>
        <MachineDetailModal worker={worker} onClose={() => {}} />
      </AppContext>
    ));
    expect(await screen.findByText('just now')).toBeInTheDocument();
    vi.advanceTimersByTime(3 * 60_000);
    flush();
    expect(screen.getByText('3m ago')).toBeInTheDocument();
    unmount();
    app.dispose();
  });
});
