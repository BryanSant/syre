import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { QueueItem } from '../../core/models/syre.models';
import { PipelineRail } from './PipelineRail';

const item: QueueItem = {
  issue_id: 'i1',
  ref: '',
  sid: 'ti1',
  slug: 'schema',
  display_id: 'SYR-1',
  project_id: 'p1',
  project_name: 'Billing',
  kind: 'feature',
  title: 'Schema',
  priority: 'P2',
};

describe('PipelineRail Up next', () => {
  let app: AppContainer;

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
    vi.spyOn(app.api, 'getQueue').mockResolvedValue({ items: [item] });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    app.dispose();
  });

  it('shows a failed Hold instead of leaving an unhandled rejection', async () => {
    vi.spyOn(app.api, 'createHold').mockRejectedValue(new Error('hub said no'));
    const toast = vi.spyOn(app.toast, 'error').mockImplementation(() => {});
    const { unmount } = render(() => (
      <AppContext value={app}>
        <PipelineRail onOpen={() => {}} />
      </AppContext>
    ));
    fireEvent.click(await screen.findByTestId('up-next-hold'));
    await waitFor(() => expect(toast).toHaveBeenCalledWith('Could not hold it', 'hub said no'));
    expect(screen.getByTestId('up-next-hold')).not.toBeDisabled();
    unmount();
  });

  it('does not refetch the queue when a heartbeat changes nothing it reads', async () => {
    const worker = {
      id: 'w1',
      sid: 'mw1',
      name: 'box',
      host_group: '',
      os: 'linux',
      arch: 'amd64',
      isolation: 'host' as const,
      permission_mode: 'sandboxed' as const,
      tags: {},
      status: 'online' as const,
      agents: [],
      active_tasks: 0,
      last_seen_at: '2026-12-01T00:00:00Z',
      transport: 'outbound' as const,
      drained: false,
      agents_use_git_bash: false,
    };
    app.fleet.upsertWorker(worker);
    const { unmount } = render(() => (
      <AppContext value={app}>
        <PipelineRail onOpen={() => {}} />
      </AppContext>
    ));
    await screen.findByTestId('up-next-hold');
    const calls = vi.mocked(app.api.getQueue).mock.calls.length;
    app.fleet.upsertWorker({ ...worker, last_seen_at: '2026-12-01T00:00:05Z' });
    await new Promise((r) => setTimeout(r, 0));
    expect(app.api.getQueue).toHaveBeenCalledTimes(calls);
    app.fleet.upsertWorker({ ...worker, status: 'offline' as const, last_seen_at: '2026-12-01T00:00:10Z' });
    await waitFor(() => expect(app.api.getQueue).toHaveBeenCalledTimes(calls + 1));
    unmount();
  });
});
