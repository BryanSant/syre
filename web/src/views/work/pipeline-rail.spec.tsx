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

  it('renders machine rows with a 30px OS orb, two-line richer status, and non-interactive header', async () => {
    const nowIso = new Date().toISOString();
    app.fleet.upsertWorker({
      id: 'w1',
      sid: 'mw1',
      name: 'daybreak',
      host_group: '',
      os: 'darwin',
      arch: 'arm64',
      isolation: 'host',
      permission_mode: 'sandboxed',
      tags: {},
      status: 'online',
      agents: ['claude'],
      active_tasks: 1,
      last_seen_at: nowIso,
      transport: 'local',
      drained: false,
      agents_use_git_bash: false,
      load: { score: 0.25, raw: 0.25, level: 'light', cause: 'cpu', updated_at: nowIso },
      metrics: { cpu_percent: 18, mem_used_mb: 4096, mem_total_mb: 16384, loadavg: 1.4 },
    });
    app.fleet.upsertProject({
      id: 'p1',
      sid: 'pp1',
      name: 'Syre',
      is_default: false,
      autopilot: false,
      autopilot_paused: false,
      created_at: nowIso,
    });
    app.fleet.upsertTask({
      id: 't1',
      sid: 'tt1',
      worker_id: 'w1',
      agent: 'claude',
      status: 'running',
      prompt: 'Build pipeline rows',
      title: 'Machine orb layout',
      workdir: '/src/syre',
      effective_dir: '/src/syre',
      origin: 'orchestrator',
      project_id: 'p1',
      created_at: nowIso,
      started_at: nowIso,
    } as Parameters<typeof app.fleet.upsertTask>[0]);
    app.fleet.upsertTask({
      id: 't2',
      sid: 'tt2',
      worker_id: '',
      agent: 'claude',
      status: 'running',
      prompt: 'Unassigned run',
      title: 'Waiting for placement',
      workdir: '/src/syre',
      effective_dir: '/src/syre',
      origin: 'orchestrator',
      project_id: 'p1',
      created_at: nowIso,
      started_at: nowIso,
    } as Parameters<typeof app.fleet.upsertTask>[0]);

    const { container, unmount } = render(() => (
      <AppContext value={app}>
        <PipelineRail onOpen={() => {}} />
      </AppContext>
    ));

    const machineGroups = await screen.findAllByTestId('pipeline-machine');
    expect(machineGroups).toHaveLength(2);

    const daybreak = machineGroups.find((el) => el.getAttribute('data-machine') === 'daybreak')!;
    const daybreakHdr = daybreak.querySelector('.sy-pipeline-machine-hdr')!;
    expect(daybreakHdr.querySelector('button, a')).toBeNull();

    const orb = daybreakHdr.querySelector('.sy-load-avatar');
    expect(orb).toBeInTheDocument();
    expect(orb).toHaveStyle({ width: '30px', height: '30px', 'border-radius': '50%' });
    expect(orb?.querySelector('.sy-ha-os svg')).toBeInTheDocument();

    expect(daybreakHdr.querySelector('h4')).toHaveTextContent('daybreak');
    const status = daybreakHdr.querySelector<HTMLElement>('[data-testid="machine-status"]')!;
    expect(status).toHaveTextContent('light 25% · 12 GiB free');
    expect(status.style.color).toBe('var(--sy-load-light)');

    const unassigned = machineGroups.find((el) => el.getAttribute('data-machine') === 'No machine yet')!;
    const unassignedHdr = unassigned.querySelector('.sy-pipeline-machine-hdr')!;
    expect(unassignedHdr.querySelector('[data-testid="machine-orb-empty"]')).toBeInTheDocument();
    expect(unassignedHdr.querySelector('[data-testid="machine-status"]')).toHaveTextContent('not placed yet');
    expect(container.querySelector('.sy-pipeline-os')).toBeNull();

    unmount();
  });
});
