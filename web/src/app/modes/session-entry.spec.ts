import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Repo, Ticket, Worker } from '../core/models/syre.models';
import { ApiClientService } from '../core/services/api-client.service';
import { FleetStore } from '../core/state/fleet.store';
import { TicketStore } from '../core/state/ticket.store';
import { MachineDetailModalComponent } from '../layout/machine-detail-modal.component';
import { TerminalButtonComponent } from '../shared/terminal-button.component';
import { resetTooltipWarmState } from '../shared/tooltip.directive';
import { LiveWorkComponent } from './command/live-work.component';
import { ModePaletteComponent } from './mode-palette.component';
import { ModeUiStore } from './mode-ui.store';
import { QuickShellService } from './quick-shell.service';
import { MobileInboxComponent } from './mobile/mobile-inbox.component';
import { boardContext, chatTerminalContext, inboxContext, machineContext, repoContext, ticketContext, viewContext, wantsDialog } from './session-entry';
import { TakeControlService } from './take-control.service';
import { TicketPanelComponent } from './work/ticket-panel.component';
import { WorkModeComponent } from './work/work-mode.component';

const worker = (id: string, over: Partial<Worker> = {}): Worker =>
  ({ id, sid: `m-${id}`, name: `node-${id}`, host_group: 'lab', os: 'linux', arch: 'amd64', isolation: 'host', permission_mode: 'full_access', agents: ['claude', 'shell'], tags: {}, max_concurrent: 2, status: 'online', last_seen_at: new Date().toISOString(), ...over }) as Worker;

const tk = (over: Partial<Ticket> = {}): Ticket => ({
  id: 't1',
  sid: 'SYR-H2N68',
  project_id: 'p1',
  kind: 'feature',
  title: 'Project-first New session flow',
  body: '',
  acceptance: [],
  labels: [],
  priority: 'P2',
  status: 'ready',
  created_at: '2026-11-28T00:00:00Z',
  updated_at: '2026-11-28T00:00:00Z',
  ...over,
});

describe('entry point contexts (docs/design/work-context.md)', () => {
  it('Work on it: project, ticket and its repo bindings', () => {
    expect(ticketContext(tk(), [{ repo_id: 'r1' }, { repo_id: 'r2' }])).toEqual({ projectId: 'p1', ticketId: 't1', repoIds: ['r1', 'r2'] });
    // No bindings: the work context offers the project's repos.
    expect(ticketContext(tk(), [])).toEqual({ projectId: 'p1', ticketId: 't1' });
  });

  it('Chat on a repo: project and repo; machine detail: the machine', () => {
    expect(repoContext({ id: 'r1', project_id: 'p1' } as Repo)).toEqual({ projectId: 'p1', repoIds: ['r1'] });
    expect(machineContext(worker('w1'))).toEqual({ workerId: 'w1' });
    expect(machineContext(null)).toEqual({});
  });

  it('New task: the open ticket’s project, else nothing (the board has no project filter)', () => {
    expect(boardContext(tk({ project_id: 'p9' }))).toEqual({ projectId: 'p9' });
    expect(boardContext(null)).toEqual({});
  });

  it('palette: the view’s ticket on Work, its machine on Fleet, an open machine dialog first', () => {
    const deps = {
      ticketBySid: (sid: string) => (sid === 'SYR-H2N68' ? tk() : undefined),
      workerBySid: (sid: string) => (sid === 'm-w2' ? worker('w2') : undefined),
    };
    expect(viewContext('/work/SYR-H2N68', deps)).toEqual({ projectId: 'p1', ticketId: 't1' });
    expect(viewContext('/work/SYR-H2N68?x=1', deps)).toEqual({ projectId: 'p1', ticketId: 't1' });
    expect(viewContext('/work/t-adhoc', deps)).toEqual({});
    expect(viewContext('/work', deps)).toEqual({});
    expect(viewContext('/fleet/m-w2', deps)).toEqual({ workerId: 'w2' });
    expect(viewContext('/command', deps)).toEqual({});
    expect(viewContext('/work/SYR-H2N68', { ...deps, inspectedWorkerId: 'w7' })).toEqual({ workerId: 'w7' });
  });

  it('chat header: a Commander chat’s scope machine and folder; an agent chat’s machine and cwd', () => {
    const online = (id: string) => id !== 'off';
    expect(chatTerminalContext({ commander: true, scope: { kind: 'all' }, folder: '~/src/syre', online })).toEqual({ paths: ['~/src/syre'] });
    expect(chatTerminalContext({ commander: true, scope: { kind: 'machine', id: 'w1' }, folder: '~', online })).toEqual({ workerId: 'w1' });
    expect(chatTerminalContext({ commander: true, scope: { kind: 'machines', ids: ['off', 'w2'] }, online })).toEqual({ workerId: 'w2' });
    expect(chatTerminalContext({ commander: true, scope: { kind: 'group', id: 'g' }, scopeMachineIds: ['w3'], online })).toEqual({ workerId: 'w3' });
    expect(chatTerminalContext({ commander: false, workerId: 'w4', folder: '/srv/app' })).toEqual({ workerId: 'w4', paths: ['/srv/app'] });
    expect(chatTerminalContext({ commander: false })).toEqual({});
  });

  it('phone inbox: nothing', () => {
    expect(inboxContext()).toEqual({});
  });

  it('⌥ asks for the dialog', () => {
    expect(wantsDialog({ altKey: true })).toBe(true);
    expect(wantsDialog({ altKey: false })).toBe(false);
    expect(wantsDialog(null)).toBe(false);
  });
});

describe('Terminal entry points', () => {
  let open: ReturnType<typeof vi.fn>;
  let api: Record<string, ReturnType<typeof vi.fn>>;

  beforeEach(() => {
    resetTooltipWarmState();
    open = vi.fn(async () => true);
    api = {
      setUnauthorizedHandler: vi.fn(),
      getHeatHistory: vi.fn(async () => {
        throw new Error('none');
      }),
      getTicket: vi.fn(async () => ({ ticket: tk(), blocked_by: [], repo_bindings: [{ ticket_id: 't1', repo_id: 'r1' }] })),
      listTicketComments: vi.fn(async () => ({ comments: [] })),
      listTicketAttempts: vi.fn(async () => ({ attempts: [] })),
      getTicketPacket: vi.fn(async () => ({ packet: {}, text: '', tokens: 0 })),
      getTicketScope: vi.fn(async () => ({ scope: { kind: 'all' } })),
    };
    TestBed.configureTestingModule({
      providers: [provideRouter([]), { provide: ApiClientService, useValue: api }, { provide: QuickShellService, useValue: { open } }],
    });
  });

  afterEach(() => TestBed.resetTestingModule());

  const flush = async () => {
    for (let i = 0; i < 10; i++) await Promise.resolve();
  };

  describe('ModeUiStore.terminal', () => {
    it('a plain click opens a home-folder shell at once, no dialog', async () => {
      const ui = TestBed.inject(ModeUiStore);
      ui.terminal({ altKey: false });
      await flush();
      expect(open).toHaveBeenCalledWith('');
      expect(ui.sessionRequest()).toBeNull();
    });

    it('a plain click on a machine’s Terminal puts the shell on that machine', async () => {
      const ui = TestBed.inject(ModeUiStore);
      ui.terminal(null, worker('w2'));
      await flush();
      expect(open).toHaveBeenCalledWith('w2');
      expect(ui.sessionRequest()).toBeNull();
    });

    it('⌥-click opens the dialog with the entry point’s context', () => {
      const ui = TestBed.inject(ModeUiStore);
      ui.terminal({ altKey: true }, null, { workerId: 'w3' });
      expect(open).not.toHaveBeenCalled();
      expect(ui.sessionRequest()).toEqual({ kind: 'terminal', worker: null, context: { workerId: 'w3' } });
    });

    it('opens the dialog when the shell can’t start', async () => {
      open.mockResolvedValueOnce(false);
      const ui = TestBed.inject(ModeUiStore);
      ui.terminal();
      await flush();
      expect(ui.sessionRequest()?.kind).toBe('terminal');
    });
  });

  describe('TerminalButtonComponent', () => {
    @Component({
      standalone: true,
      imports: [TerminalButtonComponent],
      template: `<sy-terminal-button (shell)="shells = shells + 1" (ask)="asks = asks + 1" />`,
    })
    class Host {
      shells = 0;
      asks = 0;
    }

    it('plain click: shell; ⌥-click and Terminal in a project…: ask', async () => {
      const fixture = TestBed.createComponent(Host);
      document.body.appendChild(fixture.nativeElement);
      fixture.detectChanges();
      const el = fixture.nativeElement as HTMLElement;
      const main = el.querySelector('[data-testid="terminal-shell"]') as HTMLButtonElement;
      main.dispatchEvent(new MouseEvent('click', { bubbles: true }));
      expect(fixture.componentInstance.shells).toBe(1);
      main.dispatchEvent(new MouseEvent('click', { bubbles: true, altKey: true }));
      expect(fixture.componentInstance.asks).toBe(1);

      (el.querySelector('[data-testid="terminal-menu"]') as HTMLButtonElement).click();
      fixture.detectChanges();
      await fixture.whenStable();
      const item = document.querySelector('[data-testid="terminal-in-project"]') as HTMLButtonElement;
      expect(item.textContent).toContain('Terminal in a project…');
      item.click();
      expect(fixture.componentInstance.asks).toBe(2);
      expect(fixture.componentInstance.shells).toBe(1);
      fixture.nativeElement.remove();
    });
  });

  describe('Live work', () => {
    function render() {
      const fleet = TestBed.inject(FleetStore);
      fleet.upsertWorker(worker('w1'));
      const ui = TestBed.inject(ModeUiStore);
      ui.fleetLoaded.set(true);
      const fixture = TestBed.createComponent(LiveWorkComponent);
      document.body.appendChild(fixture.nativeElement);
      fixture.detectChanges();
      return { fixture, ui, el: fixture.nativeElement as HTMLElement };
    }

    it('Terminal: plain click is a shell at once, ⌥-click opens the dialog', async () => {
      const { fixture, ui, el } = render();
      const main = el.querySelector('[data-testid="live-work-terminal"] [data-testid="terminal-shell"]') as HTMLButtonElement;
      main.click();
      await flush();
      expect(open).toHaveBeenCalledTimes(1);
      expect(ui.sessionRequest()).toBeNull();

      main.dispatchEvent(new MouseEvent('click', { bubbles: true, altKey: true }));
      expect(ui.sessionRequest()).toEqual({ kind: 'terminal', worker: null });
      expect(open).toHaveBeenCalledTimes(1);
      fixture.nativeElement.remove();
    });
  });

  describe('palette', () => {
    function render(url: string) {
      const router = TestBed.inject(Router);
      vi.spyOn(router, 'url', 'get').mockReturnValue(url);
      TestBed.inject(FleetStore).upsertWorker(worker('w2'));
      TestBed.inject(TicketStore).tickets.set([tk()]);
      const fixture = TestBed.createComponent(ModePaletteComponent);
      fixture.detectChanges();
      const cmp = fixture.componentInstance;
      const item = (id: string) => cmp.items().find((i) => i.id === id)!;
      return { cmp, item, ui: TestBed.inject(ModeUiStore) };
    }

    it('New agent chat… passes the selected ticket on Work', () => {
      const { cmp, item, ui } = render('/work/SYR-H2N68');
      cmp.run(item('new-chat'));
      expect(ui.sessionRequest()).toEqual({ kind: 'chat', worker: null, context: { projectId: 'p1', ticketId: 't1' } });
    });

    it('New terminal: a shell at once (on the Fleet view’s machine); ⌥↵ and Terminal in a project… open the dialog', async () => {
      const { cmp, item, ui } = render('/fleet/m-w2');
      cmp.run(item('new-term'));
      await flush();
      expect(open).toHaveBeenCalledWith('w2');
      expect(ui.sessionRequest()).toBeNull();

      cmp.run(item('new-term'), { altKey: true });
      expect(ui.sessionRequest()).toEqual({ kind: 'terminal', worker: null, context: { workerId: 'w2' } });
      ui.sessionRequest.set(null);

      cmp.run(item('new-term-project'));
      expect(ui.sessionRequest()).toEqual({ kind: 'terminal', worker: null, context: { workerId: 'w2' } });
      expect(open).toHaveBeenCalledTimes(1);
    });
  });

  describe('ticket panel', () => {
    it('Work on it opens New session with the project, the ticket and its repos', async () => {
      TestBed.inject(TicketStore).tickets.set([tk()]);
      const fixture = TestBed.createComponent(TicketPanelComponent);
      fixture.componentRef.setInput('ticket', tk());
      fixture.detectChanges();
      await fixture.whenStable();
      await new Promise((r) => setTimeout(r, 0));
      fixture.detectChanges();
      const btn = (fixture.nativeElement as HTMLElement).querySelector('[data-testid="ticket-work-on-it"]') as HTMLButtonElement;
      expect(btn.textContent).toContain('Work on it');
      btn.click();
      expect(TestBed.inject(ModeUiStore).sessionRequest()).toEqual({ kind: 'chat', worker: null, context: { projectId: 'p1', ticketId: 't1', repoIds: ['r1'] } });
    });
  });

  describe('Work: New task', () => {
    it('passes nothing with no ticket open', () => {
      TestBed.inject(TicketStore).loaded.set(true);
      const fixture = TestBed.createComponent(WorkModeComponent);
      fixture.detectChanges();
      ((fixture.nativeElement as HTMLElement).querySelector('[data-testid="new-task"]') as HTMLButtonElement).click();
      expect(TestBed.inject(ModeUiStore).sessionRequest()).toEqual({ kind: 'chat', worker: null, context: {} });
    });
  });

  describe('phone inbox', () => {
    function render() {
      const ui = TestBed.inject(ModeUiStore);
      const fixture = TestBed.createComponent(MobileInboxComponent);
      fixture.detectChanges();
      return { fixture, ui, el: fixture.nativeElement as HTMLElement };
    }

    it('New session opens the dialog knowing nothing, one step per screen from the project', () => {
      TestBed.inject(FleetStore).upsertWorker(worker('w1'));
      const { fixture, ui, el } = render();
      ui.fleetLoaded.set(true);
      fixture.detectChanges();
      const btn = el.querySelector('[data-testid="mobile-new-session"]') as HTMLButtonElement;
      expect(btn.textContent).toContain('New session');
      btn.click();
      expect(ui.sessionRequest()).toEqual({ kind: 'chat', worker: null, context: {} });
    });

    it('first run has no New session: Add a machine comes first', () => {
      const { fixture, ui, el } = render();
      ui.fleetLoaded.set(true);
      fixture.detectChanges();
      expect(el.querySelector('[data-testid="mobile-new-session"]')).toBeNull();
    });
  });

  describe('machine detail', () => {
    it('Terminal: plain click emits the one-click shell, ⌥-click the dialog; New Chat stays the dialog', () => {
      const fixture = TestBed.createComponent(MachineDetailModalComponent);
      fixture.componentRef.setInput('worker', worker('w5'));
      const got: string[] = [];
      fixture.componentInstance.startTerminal.subscribe((w) => got.push(`shell:${w.id}`));
      fixture.componentInstance.startTerminalIn.subscribe((w) => got.push(`ask:${w.id}`));
      fixture.componentInstance.startChat.subscribe((w) => got.push(`chat:${w.id}`));
      fixture.detectChanges();
      const el = fixture.nativeElement as HTMLElement;
      const main = el.querySelector('[data-testid="machine-terminal"] [data-testid="terminal-shell"]') as HTMLButtonElement;
      main.click();
      main.dispatchEvent(new MouseEvent('click', { bubbles: true, altKey: true }));
      expect(got).toEqual(['shell:w5', 'ask:w5']);
    });
  });
});

describe('QuickShellService', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('starts a home-folder terminal with no project on the session-defaults machine and takes control', async () => {
    const createSession = vi.fn(async () => ({ task_id: 'task-9', status: 'queued' }));
    const set = vi.fn(async () => undefined);
    TestBed.configureTestingModule({
      providers: [provideRouter([]), { provide: ApiClientService, useValue: { createSession, setUnauthorizedHandler: vi.fn() } }, { provide: TakeControlService, useValue: { set } }],
    });
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker('w1', { name: 'localhost' }));
    vi.spyOn(fleet, 'refresh').mockResolvedValue();
    vi.spyOn(fleet, 'loadSettings').mockResolvedValue();
    const ok = await TestBed.inject(QuickShellService).open();
    expect(ok).toBe(true);
    expect(createSession).toHaveBeenCalledWith(
      expect.objectContaining({ worker_selector: { worker_id: 'w1' }, session_kind: 'terminal', agent: 'shell', repo_path: '~', use_worktree: false, prompt: '' }),
    );
    const req = createSession.mock.calls[0] as unknown as [Record<string, unknown>];
    expect(req[0]['project_id']).toBeUndefined();
    expect(req[0]['branch']).toBeUndefined();
    expect(set).toHaveBeenCalledWith('task-9', true);
  });

  it('reports false with no machine, or when the hub refuses', async () => {
    const createSession = vi.fn(async () => {
      throw new Error('no');
    });
    TestBed.configureTestingModule({
      providers: [provideRouter([]), { provide: ApiClientService, useValue: { createSession, setUnauthorizedHandler: vi.fn() } }],
    });
    const svc = TestBed.inject(QuickShellService);
    expect(await svc.open()).toBe(false);
    expect(createSession).not.toHaveBeenCalled();
    expect(await svc.open('w1')).toBe(false);
  });
});
