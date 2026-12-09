import { render, screen } from '@solidjs/testing-library';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer } from '../core/app-context';
import type { Worker } from '../core/models/syre.models';
import { MachineDetailModal } from './MachineDetailModal';

describe('MachineDetailModal', () => {
  afterEach(() => vi.restoreAllMocks());

  it('says a guest machine is started as a guest on its host, not on the hub machine (F10)', async () => {
    const app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.api, 'getWorkerDaemon').mockReturnValue(new Promise(() => undefined));
    app.fleet.upsertWorker({ id: 'host-1', name: 'bocaminipc', status: 'online' } as Worker);
    const guest = {
      id: 'g-1',
      name: 'ubuntu',
      status: 'offline',
      launch: 'guest',
      parent_worker_id: 'host-1',
      guest_kind: 'wsl',
      guest_target: 'Ubuntu-24.04',
    } as Worker;
    const { unmount } = render(() => (
      <AppContext value={app}>
        <MachineDetailModal worker={guest} onClose={() => undefined} />
      </AppContext>
    ));
    const row = await screen.findByTestId('worker-launch');
    expect(row.textContent).toContain('as a wsl guest (Ubuntu-24.04) on bocaminipc');
    unmount();
    app.dispose();
  });
});
