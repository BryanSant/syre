import { TestBed } from '@angular/core/testing';
import { provideRouter } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { MachineDaemonStatus, Worker } from '../core/models/syre.models';
import { ApiClientService } from '../core/services/api-client.service';
import { MachineDetailModalComponent } from './machine-detail-modal.component';

function worker(status: string): Worker {
  return {
    id: 'w1',
    sid: 'mw1',
    name: 'box',
    host_group: 'lab',
    os: 'linux',
    arch: 'amd64',
    isolation: 'host',
    permission_mode: 'full_access',
    agents: ['claude'],
    tags: {},
    max_concurrent: 2,
    status,
    last_seen_at: new Date().toISOString(),
    launch: 'ssh',
    ssh_target: 'me@box',
  } as Worker;
}

const refused: MachineDaemonStatus = {
  worker_id: 'w1',
  via: 'ssh',
  report: {
    installed: true,
    running: false,
    failure: {
      at: '2026-12-05T10:00:00Z',
      code: 1,
      reason: 'socket path too long',
      log: '/h/logs/syred.log',
      log_tail: ['starting', 'syred exits: socket path too long'],
    },
  },
  summary: 'syred exited with status 1: socket path too long (log: /h/logs/syred.log)',
  at: '2026-12-05T10:00:01Z',
};

// An offline machine's detail asks the hub, once, why its syred is not running, and
// shows the answer with the end of the daemon's log; "Ask again" asks afresh. An online
// machine asks nothing.
describe('machine detail: why syred is not running', () => {
  let getWorkerDaemon: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    getWorkerDaemon = vi.fn(async () => refused);
    TestBed.configureTestingModule({
      providers: [
        {
          provide: ApiClientService,
          useValue: {
            setUnauthorizedHandler: vi.fn(),
            getLoadHistory: vi.fn(async () => {
              throw new Error('none');
            }),
            getWorkerPorts: vi.fn(async () => ({ worker_id: 'w1', ports: [], collected_at: '', fresh: true })),
            getWorkerDaemon,
          },
        },
        provideRouter([]),
      ],
    });
  });

  afterEach(() => TestBed.resetTestingModule());

  async function render(w: Worker) {
    const fixture = TestBed.createComponent(MachineDetailModalComponent);
    fixture.componentRef.setInput('worker', w);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return { fixture, root: fixture.nativeElement as HTMLElement };
  }

  it('asks an offline machine and shows the reason and the log', async () => {
    const { fixture, root } = await render(worker('offline'));
    expect(getWorkerDaemon).toHaveBeenCalledTimes(1);
    expect(getWorkerDaemon).toHaveBeenCalledWith('w1', false);
    const summary = root.querySelector('[data-testid="worker-daemon-summary"]') as HTMLElement;
    expect(summary.textContent).toContain('syred exited with status 1: socket path too long');
    const log = root.querySelector('[data-testid="worker-daemon-log"]') as HTMLElement;
    expect(log.textContent).toContain('syred exits: socket path too long');

    (root.querySelector('[data-testid="worker-daemon-status-ask"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(getWorkerDaemon).toHaveBeenLastCalledWith('w1', true);
  });

  it('says when the hub cannot ask', async () => {
    getWorkerDaemon.mockResolvedValue({
      worker_id: 'w1',
      cannot_ask: 'SSH cannot reach me@box',
      summary: 'The hub cannot ask this machine why syred is not running: SSH cannot reach me@box',
      at: '2026-12-05T10:00:01Z',
    } satisfies MachineDaemonStatus);
    const { root } = await render(worker('offline'));
    const summary = root.querySelector('[data-testid="worker-daemon-summary"]') as HTMLElement;
    expect(summary.textContent).toContain('cannot ask');
  });

  it('asks nothing of an online machine', async () => {
    const { root } = await render(worker('online'));
    expect(getWorkerDaemon).not.toHaveBeenCalled();
    expect(root.querySelector('[data-testid="worker-daemon-status"]')).toBeNull();
  });
});
