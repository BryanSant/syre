import { fireEvent, render, screen, waitFor } from '@solidjs/testing-library';
import { createSignal } from 'solid-js';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { QueueItem, Worker } from '../../core/models/syre.models';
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

describe('PipelineRail', () => {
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

  const nowIso = new Date().toISOString();
  const base: Omit<Worker, 'id' | 'sid' | 'name'> = {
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
  };
  type TaskArg = Parameters<typeof app.fleet.upsertTask>[0];
  const task = (id: string, over: Record<string, unknown>): TaskArg =>
    ({
      id,
      sid: `t${id}`,
      worker_id: 'w1',
      agent: 'claude',
      status: 'running',
      prompt: `Do ${id}`,
      title: `Task ${id}`,
      workdir: '/src/syre',
      effective_dir: '/src/syre',
      origin: 'orchestrator',
      project_id: 'p1',
      created_at: nowIso,
      started_at: nowIso,
      ...over,
    }) as TaskArg;
  const seedProject = () =>
    app.fleet.upsertProject({
      id: 'p1',
      sid: 'pp1',
      name: 'Syre',
      is_default: false,
      autopilot: false,
      autopilot_paused: false,
      created_at: nowIso,
    });

  it('lists sessions of several machines straight under their project, under a "Projects" header, with no machine header', async () => {
    app.fleet.upsertWorker({
      ...base,
      id: 'w1',
      sid: 'mw1',
      name: 'daybreak',
      load: { score: 0.25, raw: 0.25, level: 'light', cause: 'cpu', updated_at: nowIso },
      metrics: { cpu_percent: 18, mem_used_mb: 4096, mem_total_mb: 16384, loadavg: 1.4 },
    });
    app.fleet.upsertWorker({ ...base, id: 'w2', sid: 'mw2', name: 'nightfall', os: 'linux' });
    seedProject();
    app.fleet.upsertTask(task('t1', { title: 'First run' }));
    app.fleet.upsertTask(task('t2', { title: 'Second run', worker_id: 'w2' }));
    app.fleet.upsertTask(task('t3', { title: 'Waiting for placement', worker_id: '' }));

    const { container, unmount } = render(() => (
      <AppContext value={app}>
        <PipelineRail onOpen={() => {}} />
      </AppContext>
    ));

    const header = await screen.findByTestId('pipeline-projects-section');
    expect(header).toHaveClass('sy-pipeline-band-hdr');
    expect(header.querySelector('.sy-pipeline-band-title')).toHaveTextContent(/^Projects$/);

    const project = container.querySelector<HTMLElement>('section[data-project="Syre"]')!;
    expect(project.querySelector('h3')).toHaveTextContent('Syre');
    expect(project).toHaveTextContent('3 tasks');
    // The three sessions are rows of one list, the project's; nothing sits between it and them.
    const lines = [...project.querySelectorAll<HTMLElement>('.sy-pipeline-line')];
    expect(lines.map((l) => l.textContent)).toEqual(
      expect.arrayContaining([
        expect.stringContaining('First run'),
        expect.stringContaining('Second run'),
        expect.stringContaining('Waiting for placement'),
      ]),
    );
    expect(lines).toHaveLength(3);
    expect(new Set(lines.map((l) => l.closest('ul')))).toHaveProperty('size', 1);
    expect(lines[0].closest('ul')!.parentElement).toBe(project);
    expect(container.querySelector('h4')).toBeNull();
    expect(container.querySelector('.sy-load-avatar')).toBeNull();
    expect(project).not.toHaveTextContent(/No machine yet|not placed yet|Unknown machine/);
    // The row's own spinner says which machine it runs on (its tooltip and accessible name); an unplaced one names none.
    const spinnerOf = (title: string) =>
      lines.find((l) => l.textContent!.includes(title))!.querySelector('.sy-activity-spinner')!;
    expect(spinnerOf('First run').getAttribute('aria-label')).toMatch(/ · on daybreak\b/);
    expect(spinnerOf('Second run').getAttribute('aria-label')).toMatch(/ · on nightfall\b/);
    expect(spinnerOf('Waiting for placement').getAttribute('aria-label')).not.toMatch(/ on /);

    unmount();
  });

  it('folds dormant sessions under their project, one toggle for all its machines, open while one is the open session', async () => {
    app.fleet.upsertWorker({ ...base, id: 'w1', sid: 'mw1', name: 'daybreak' });
    app.fleet.upsertWorker({ ...base, id: 'w2', sid: 'mw2', name: 'nightfall', os: 'linux' });
    seedProject();
    const longAgo = new Date(Date.now() - 30 * 3600_000).toISOString();
    const ext = { status: 'idle', origin: 'external', project_id: '', workdir: '/tmp/x' };
    app.fleet.upsertTask(task('live', { title: 'Live work' }));
    app.fleet.upsertTask(task('d1', { ...ext, title: 'Dormant on daybreak' }));
    app.fleet.upsertTask(task('d2', { ...ext, title: 'Dormant on nightfall', worker_id: 'w2' }));
    for (const id of ['d1', 'd2']) {
      app.activity.apply({ task_id: id, state: 'done', coarse: true, since: longAgo, at: longAgo });
    }

    const [activeId, setActiveId] = createSignal('');
    const { container, unmount } = render(() => (
      <AppContext value={app}>
        <PipelineRail activeId={activeId()} onOpen={() => {}} />
      </AppContext>
    ));

    const toggle = await screen.findByTestId('dormant-toggle');
    expect(screen.getAllByTestId('dormant-toggle')).toHaveLength(1);
    expect(toggle).toHaveTextContent('2 dormant · idle over a day');
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(toggle.closest('section')).toHaveAttribute('data-project', 'External Agents');
    expect(screen.queryAllByTestId('dormant-line')).toHaveLength(0);
    // The project with nothing dormant has no toggle.
    expect(container.querySelector('section[data-project="Syre"] [data-testid="dormant-toggle"]')).toBeNull();

    fireEvent.click(toggle);
    await waitFor(() => expect(screen.getAllByTestId('dormant-line')).toHaveLength(2));
    expect(toggle).toHaveTextContent('hide dormant');
    fireEvent.click(toggle);
    await waitFor(() => expect(screen.queryAllByTestId('dormant-line')).toHaveLength(0));

    // Opening one of the project's dormant sessions opens the list, whichever machine it is on.
    setActiveId('d2');
    await waitFor(() => expect(screen.getAllByTestId('dormant-line')).toHaveLength(2));
    expect(screen.getByTestId('dormant-toggle')).toHaveAttribute('aria-expanded', 'true');

    unmount();
  });
});
