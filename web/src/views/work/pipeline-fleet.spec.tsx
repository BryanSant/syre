import { render, screen, waitFor } from '@solidjs/testing-library';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AppContext, createAppContainer, type AppContainer } from '../../core/app-context';
import type { Worker } from '../../core/models/syre.models';
import { loadTextColor } from '../../shared/spinner-logic';
import { PipelineFleet } from './PipelineFleet';

const nowIso = new Date().toISOString();

const worker = (id: string, name: string, over: Partial<Worker> = {}): Worker => ({
  id,
  sid: `m${id}`,
  name,
  host_group: '',
  os: 'linux',
  arch: 'amd64',
  isolation: 'host',
  permission_mode: 'sandboxed',
  tags: {},
  status: 'online',
  agents: ['claude'],
  active_tasks: 0,
  last_seen_at: nowIso,
  transport: 'outbound',
  drained: false,
  agents_use_git_bash: false,
  ...over,
});

const loadOf = (score: number): NonNullable<Worker['load']> => ({
  score,
  raw: score,
  level: score < 0.34 ? 'light' : score < 0.67 ? 'medium' : 'heavy',
  cause: 'cpu',
  updated_at: nowIso,
});

describe('PipelineFleet', () => {
  let app: AppContainer;

  beforeEach(() => {
    app = createAppContainer({ hostWindow: null });
  });

  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    delete (HTMLElement.prototype as { animate?: unknown }).animate;
    app.dispose();
  });

  const mount = () =>
    render(() => (
      <AppContext value={app}>
        <PipelineFleet />
      </AppContext>
    ));
  const rowNames = (root: ParentNode) =>
    [...root.querySelectorAll<HTMLElement>('[data-testid="pipeline-fleet-machine"]')].map((el) => el.dataset['machine']);

  it('shows nothing while the fleet has no machine', () => {
    const { container, unmount } = mount();
    expect(container.querySelector('[data-testid="pipeline-fleet-section"]')).toBeNull();
    unmount();
  });

  it('has a Fleet band header and a Total Load row with the fleet load and its running tasks, and no avatar for the fleet', async () => {
    app.fleet.upsertWorker(
      worker('w1', 'daybreak', {
        os: 'darwin',
        active_tasks: 2,
        load: loadOf(0.25),
        metrics: { cpu_percent: 18, mem_used_mb: 4096, mem_total_mb: 16384, loadavg: 1.4 },
      }),
    );
    app.fleet.upsertWorker(worker('w2', 'nightfall', { active_tasks: 1 }));
    const { unmount } = mount();

    const section = await screen.findByTestId('pipeline-fleet-section');
    expect(section).toHaveClass('shrink-0');
    const header = section.firstElementChild!;
    expect(header).toHaveClass('sy-pipeline-band-hdr');
    expect(header.children).toHaveLength(1);
    expect(header.firstElementChild).toHaveClass('sy-pipeline-band-title');
    expect(header).toHaveTextContent(/^Fleet$/);

    const total = screen.getByTestId('pipeline-fleet-total');
    expect(total.previousElementSibling).toBe(header);
    const name = total.querySelector('h3')!;
    expect(name).toHaveTextContent(/^Total Load$/);
    expect(name).toHaveClass('fs-13.5', 'font-semibold');
    const score = app.fleet.fleetCapacity().load!.score;
    const pct = screen.getByTestId('pipeline-fleet-load');
    expect(name.nextElementSibling).toBe(pct);
    expect(pct).toHaveTextContent(new RegExp(`^${Math.round(score * 100)}%$`));
    expect(pct).toHaveClass('font-mono-ide', 'fs-11');
    expect(pct.style.color).toBe(loadTextColor(score));
    const tasks = screen.getByTestId('pipeline-fleet-tasks');
    expect(tasks).toHaveTextContent(/^3 tasks$/);
    expect(tasks).toHaveClass('ml-auto', 'font-mono-ide', 'fs-11');

    // The only load avatars are the machines'.
    expect(section.querySelectorAll('.sy-load-avatar')).toHaveLength(2);
    expect(header.querySelector('.sy-load-avatar')).toBeNull();
    expect(total.querySelector('.sy-load-avatar')).toBeNull();

    app.fleet.upsertWorker(worker('w1', 'daybreak', { os: 'darwin', active_tasks: 0, load: loadOf(0.25) }));
    app.fleet.upsertWorker(worker('w2', 'nightfall', { active_tasks: 1 }));
    await waitFor(() => expect(tasks).toHaveTextContent(/^1 task$/));
    unmount();
  });

  it('says "0 tasks" and leaves the percent out when the fleet has no load', async () => {
    app.fleet.upsertWorker(worker('w1', 'asleep', { status: 'offline', active_tasks: 3, load: loadOf(0.9) }));
    const { unmount } = mount();
    expect(await screen.findByTestId('pipeline-fleet-tasks')).toHaveTextContent(/^0 tasks$/);
    expect(screen.queryByTestId('pipeline-fleet-load')).toBeNull();
    expect(screen.getByTestId('pipeline-fleet-total')).toHaveTextContent(/^Total Load0 tasks$/);
    unmount();
  });

  it('draws a machine as a link to Fleet: 30px OS load avatar, name over status, and its running tasks', async () => {
    app.fleet.upsertWorker(
      worker('w1', 'daybreak', {
        os: 'darwin',
        active_tasks: 2,
        load: loadOf(0.25),
        metrics: { cpu_percent: 18, mem_used_mb: 4096, mem_total_mb: 16384, loadavg: 1.4 },
      }),
    );
    // Offline, with the load and metrics of its last heartbeat still on the record.
    app.fleet.upsertWorker(
      worker('w2', 'asleep', {
        os: 'darwin',
        status: 'offline',
        active_tasks: 0,
        load: loadOf(0.9),
        metrics: { cpu_percent: 95, mem_used_mb: 16000, mem_total_mb: 16384, loadavg: 9 },
      }),
    );
    // Online, an OS without a mark, no load sample and no metrics yet.
    app.fleet.upsertWorker(worker('w3', 'bsd-box', { os: 'freebsd' }));
    const { unmount } = mount();

    const rows = await screen.findAllByTestId('pipeline-fleet-machine');
    expect(rows.map((r) => r.dataset['machine'])).toEqual(['daybreak', 'bsd-box', 'asleep']);
    for (const r of rows) {
      expect(r.tagName).toBe('A');
      expect(r).toHaveAttribute('href', '/fleet');
    }

    const [daybreak, bsd, asleep] = rows;
    const orb = daybreak.querySelector('.sy-load-avatar')!;
    expect(orb).toHaveStyle({ width: '30px', height: '30px', 'border-radius': '50%' });
    expect(orb.querySelector('.sy-ha-os svg')).toBeInTheDocument();
    const name = orb.nextElementSibling!.firstElementChild!;
    expect(name).toHaveTextContent(/^daybreak$/);
    expect(name).toHaveClass('fs-12.5', 'font-semibold', 'truncate');
    const status = daybreak.querySelector<HTMLElement>('[data-testid="pipeline-fleet-machine-status"]')!;
    expect(status).toHaveTextContent('light 25% · 12 GiB free');
    expect(status.style.color).toBe('var(--sy-load-light)');
    expect(daybreak.querySelector('[data-testid="pipeline-fleet-machine-tasks"]')).toHaveTextContent(/^2 running$/);

    const asleepStatus = asleep.querySelector<HTMLElement>('[data-testid="pipeline-fleet-machine-status"]')!;
    expect(asleepStatus).toHaveTextContent(/^offline$/);
    expect(asleepStatus.style.color).toBe('var(--sy-text-muted)');
    const asleepOrb = asleep.querySelector('.sy-load-avatar')!;
    expect(asleepOrb).toHaveAttribute('aria-label', 'asleep · no load data');
    expect(asleepOrb).not.toHaveClass('sy-ha-drift');
    expect(asleep.querySelector('[data-testid="pipeline-fleet-machine-tasks"]')).toBeNull();

    expect(bsd.querySelector('[data-testid="pipeline-fleet-machine-status"]')).toHaveTextContent(/^online$/);
    const bsdOrb = bsd.querySelector('.sy-load-avatar')!;
    expect(bsdOrb.querySelector('.sy-ha-os svg')).toBeInTheDocument();
    expect(bsdOrb.textContent).toBe('');
    expect(bsd.querySelector('[data-testid="pipeline-fleet-machine-tasks"]')).toBeNull();
    unmount();
  });

  it('shows the four machines that rank first and links "N more" to Fleet', async () => {
    const scores = [0.1, 0.6, 0.3, 0.5, 0.2, 0.4];
    scores.forEach((s, i) => app.fleet.upsertWorker(worker(`w${i}`, `box-${i}`, { load: loadOf(s) })));
    const { container, unmount } = mount();
    await screen.findByTestId('pipeline-fleet-section');
    expect(rowNames(container)).toEqual(['box-1', 'box-3', 'box-5', 'box-2']);
    const more = screen.getByTestId('pipeline-fleet-more');
    expect(more.tagName).toBe('A');
    expect(more).toHaveAttribute('href', '/fleet');
    expect(more).toHaveClass('sy-pipeline-more');
    expect(more).toHaveTextContent(/^2 more$/);

    // A machine that was not shown becomes the most loaded: it is the first row.
    app.fleet.upsertWorker(worker('w0', 'box-0', { load: loadOf(0.95) }));
    await waitFor(() => expect(rowNames(container)).toEqual(['box-0', 'box-1', 'box-3', 'box-5']));
    expect(more).toHaveTextContent(/^2 more$/);
    unmount();
  });

  it('has no "more" link for four machines or fewer', async () => {
    for (let i = 0; i < 4; i++) app.fleet.upsertWorker(worker(`w${i}`, `box-${i}`));
    const { unmount } = mount();
    expect(await screen.findAllByTestId('pipeline-fleet-machine')).toHaveLength(4);
    expect(screen.queryByTestId('pipeline-fleet-more')).toBeNull();
    unmount();
  });

  describe('motion', () => {
    let animate: ReturnType<typeof vi.fn>;
    const frame = () => new Promise<void>((r) => setTimeout(r, 0));

    /** Rows stack 40px apart in their order in the list; anything else is the section. */
    function layoutRect(this: HTMLElement): DOMRect {
      if (!this.isConnected) return new DOMRect(0, 0, 0, 0);
      if (!this.hasAttribute('data-flip-id')) return new DOMRect(0, 0, 300, 400);
      const index = [...this.parentElement!.children].filter((c) => c.hasAttribute('data-flip-id')).indexOf(this);
      return new DOMRect(0, 60 + index * 40, 300, 40);
    }

    beforeEach(() => {
      animate = vi.fn(() => ({ cancel: vi.fn(), onfinish: null, oncancel: null }) as unknown as Animation);
      Object.defineProperty(HTMLElement.prototype, 'animate', { configurable: true, value: animate });
      vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(layoutRect as never);
      vi.stubGlobal('requestAnimationFrame', (cb: FrameRequestCallback) => setTimeout(() => cb(0), 0) as unknown as number);
      vi.stubGlobal('cancelAnimationFrame', (id: number) => clearTimeout(id));
    });

    const itemOf = (container: HTMLElement, name: string) =>
      container.querySelector<HTMLElement>(`[data-machine="${name}"]`)!.closest<HTMLElement>('.sy-presence-item')!;
    const glides = () =>
      animate.mock.calls.map(([frames], i) => ({
        id: (animate.mock.contexts[i] as HTMLElement).dataset['flipId'],
        from: (frames as Keyframe[])[0],
      }));

    it('glides two rows that swap rank to their new places, the same elements, without remounting them', async () => {
      app.fleet.upsertWorker(worker('w1', 'alpha', { load: loadOf(0.6) }));
      app.fleet.upsertWorker(worker('w2', 'bravo', { load: loadOf(0.3) }));
      const { container, unmount } = mount();
      await screen.findByTestId('pipeline-fleet-section');
      await frame();
      await frame();
      expect(rowNames(container)).toEqual(['alpha', 'bravo']);
      const alpha = itemOf(container, 'alpha');
      const bravo = itemOf(container, 'bravo');
      const alphaLink = alpha.querySelector('a')!;
      Object.assign(alpha, { syreMark: true });
      expect(animate).not.toHaveBeenCalled(); // nothing on first paint

      // A heartbeat that changes a load by less than a percent moves nothing.
      app.fleet.upsertWorker(worker('w2', 'bravo', { load: loadOf(0.304) }));
      await frame();
      expect(animate).not.toHaveBeenCalled();

      app.fleet.upsertWorker(worker('w2', 'bravo', { load: loadOf(0.9) }));
      await waitFor(() => expect(rowNames(container)).toEqual(['bravo', 'alpha']));

      // Both rows are the elements they were: moved in the list, neither left nor entered.
      expect(itemOf(container, 'alpha')).toBe(alpha);
      expect(itemOf(container, 'bravo')).toBe(bravo);
      expect(alpha.querySelector('a')).toBe(alphaLink);
      expect((alpha as HTMLElement & { syreMark?: boolean }).syreMark).toBe(true);
      expect(alpha.dataset['presence']).toBe('present');
      expect(bravo.dataset['presence']).toBe('present');
      expect(container.querySelectorAll('.sy-presence-item')).toHaveLength(2);
      expect(container.querySelector('[data-leaving]')).toBeNull();

      // FLIP: each starts where it was (40px away) and glides to where it is now.
      expect(glides()).toEqual(
        expect.arrayContaining([
          { id: 'fleet-machine:w1', from: { transform: 'translate3d(0px, -40px, 0)' } },
          { id: 'fleet-machine:w2', from: { transform: 'translate3d(0px, 40px, 0)' } },
        ]),
      );
      expect(glides()).toHaveLength(2);
      unmount();
    });

    it('grows in a machine that enters the four shown and shrinks out the one it pushes out, while the rest glide', async () => {
      [0.6, 0.5, 0.4, 0.3, 0.1].forEach((s, i) => app.fleet.upsertWorker(worker(`w${i}`, `box-${i}`, { load: loadOf(s) })));
      const { container, unmount } = mount();
      await screen.findByTestId('pipeline-fleet-section');
      await frame();
      await frame();
      expect(rowNames(container)).toEqual(['box-0', 'box-1', 'box-2', 'box-3']);
      const stayed = itemOf(container, 'box-0');
      const pushedOut = itemOf(container, 'box-3');

      app.fleet.upsertWorker(worker('w4', 'box-4', { load: loadOf(0.95) }));
      await waitFor(() => expect(rowNames(container)).toEqual(['box-4', 'box-0', 'box-1', 'box-2']));
      expect(itemOf(container, 'box-0')).toBe(stayed);
      // The new first row starts shut and grows; the row pushed out stays, inert, while it shrinks.
      expect(itemOf(container, 'box-4').dataset['presence']).toBe('entering');
      expect(pushedOut.isConnected).toBe(true);
      expect(pushedOut.dataset['presence']).toBe('leaving');
      expect(pushedOut.inert).toBe(true);
      await waitFor(() => expect(itemOf(container, 'box-4').dataset['presence']).toBe('present'));
      await waitFor(() => expect(pushedOut.isConnected).toBe(false), { timeout: 2000 });
      expect(container.querySelectorAll('.sy-presence-item')).toHaveLength(4);
      unmount();
    });
  });
});
