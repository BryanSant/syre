import { TestBed } from '@angular/core/testing';
import { Router, provideRouter } from '@angular/router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Repo, Issue, Worker } from '../core/models/syre.models';
import { ApiClientService } from '../core/services/api-client.service';
import { FleetStore } from '../core/state/fleet.store';
import { IssueStore } from '../core/state/issue.store';
import { MachineDetailModalComponent } from '../layout/machine-detail-modal.component';
import { resetTooltipWarmState } from '../shared/tooltip.directive';
import { PipelineRailComponent } from './work/pipeline-rail.component';
import { FleetViewComponent } from './fleet/fleet-view.component';
import { QuickPaletteComponent } from './quick-palette.component';
import { ViewUiStore } from './view-ui.store';
import { QuickShellService } from './quick-shell.service';
import { MobileInboxComponent } from './mobile/mobile-inbox.component';
import { boardContext, chatTerminalContext, inboxContext, machineContext, repoContext, issueContext, viewContext, wantsDialog } from './session-entry';
import { TakeControlService } from './take-control.service';
import { IssuePanelComponent } from './plan/issue-panel.component';
import { PlanViewComponent } from './plan/plan-view.component';

const worker = (id: string, over: Partial<Worker> = {}): Worker =>
  ({ id, sid: `m${id}`, name: `node-${id}`, host_group: 'lab', os: 'linux', arch: 'amd64', isolation: 'host', permission_mode: 'full_access', agents: ['claude', 'shell'], tags: {}, max_concurrent: 2, status: 'online', last_seen_at: new Date().toISOString(), ...over }) as Worker;

const tk = (over: Partial<Issue> = {}): Issue => ({
  id: 't1',
  sid: 'ih2n68',
  slug: 'project-first-new',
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
  it('Work on it: project, issue and its repo bindings', () => {
    expect(issueContext(tk(), [{ repo_id: 'r1' }, { repo_id: 'r2' }])).toEqual({ projectId: 'p1', issueId: 't1', repoIds: ['r1', 'r2'] });
    // No bindings: the work context offers the project's repos.
    expect(issueContext(tk(), [])).toEqual({ projectId: 'p1', issueId: 't1' });
  });

  it('Chat on a repo: project and repo; machine detail: the machine', () => {
    expect(repoContext({ id: 'r1', project_ids: ['p1'] } as Repo)).toEqual({ projectId: 'p1', repoIds: ['r1'] });
    expect(machineContext(worker('w1'))).toEqual({ workerId: 'w1' });
    expect(machineContext(null)).toEqual({});
  });

  it('New task: the open issue’s project, else nothing (the board has no project filter)', () => {
    expect(boardContext(tk({ project_id: 'p9' }))).toEqual({ projectId: 'p9' });
    expect(boardContext(null)).toEqual({});
  });

  it('palette: the view’s issue on Plan, its machine on Fleet, an open machine dialog first', () => {
    const deps = {
      issueBySid: (sid: string) => (sid === 'ih2n68' ? tk() : undefined),
      workerBySid: (sid: string) => (sid === 'mw2' ? worker('w2') : undefined),
    };
    expect(viewContext('/plan/ih2n68', deps)).toEqual({ projectId: 'p1', issueId: 't1' });
    expect(viewContext('/plan/ih2n68?x=1', deps)).toEqual({ projectId: 'p1', issueId: 't1' });
    // A pasted upper-case ID or ID-slug reference names the same issue.
    expect(viewContext('/plan/IH2N68', deps)).toEqual({ projectId: 'p1', issueId: 't1' });
    expect(viewContext('/plan/IH2N68-project-first-new', deps)).toEqual({ projectId: 'p1', issueId: 't1' });
    expect(viewContext('/plan/tadhoc', deps)).toEqual({});
    expect(viewContext('/plan', deps)).toEqual({});
    expect(viewContext('/fleet/mw2', deps)).toEqual({ workerId: 'w2' });
    expect(viewContext('/work', deps)).toEqual({});
    expect(viewContext('/plan/ih2n68', { ...deps, inspectedWorkerId: 'w7' })).toEqual({ workerId: 'w7' });
  });

  it('chat header: an Orchestrator chat’s scope machine and folder; an agent chat’s machine and cwd', () => {
    const online = (id: string) => id !== 'off';
    expect(chatTerminalContext({ orchestrator: true, scope: { kind: 'all' }, folder: '~/src/syre', online })).toEqual({ paths: ['~/src/syre'] });
    expect(chatTerminalContext({ orchestrator: true, scope: { kind: 'machine', id: 'w1' }, folder: '~', online })).toEqual({ workerId: 'w1' });
    expect(chatTerminalContext({ orchestrator: true, scope: { kind: 'machines', ids: ['off', 'w2'] }, online })).toEqual({ workerId: 'w2' });
    expect(chatTerminalContext({ orchestrator: true, scope: { kind: 'group', id: 'g' }, scopeMachineIds: ['w3'], online })).toEqual({ workerId: 'w3' });
    expect(chatTerminalContext({ orchestrator: false, workerId: 'w4', folder: '/srv/app' })).toEqual({ workerId: 'w4', paths: ['/srv/app'] });
    expect(chatTerminalContext({ orchestrator: false })).toEqual({});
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
      getLoadHistory: vi.fn(async () => {
        throw new Error('none');
      }),
      getIssue: vi.fn(async () => ({ issue: tk(), blocked_by: [], repo_bindings: [{ issue_id: 't1', repo_id: 'r1' }] })),
      listIssueComments: vi.fn(async () => ({ comments: [] })),
      listIssueAttempts: vi.fn(async () => ({ attempts: [] })),
      getIssuePacket: vi.fn(async () => ({ packet: {}, text: '', tokens: 0 })),
      getIssueScope: vi.fn(async () => ({ scope: { kind: 'all' } })),
    };
    TestBed.configureTestingModule({
      providers: [provideRouter([]), { provide: ApiClientService, useValue: api }, { provide: QuickShellService, useValue: { open } }],
    });
  });

  afterEach(() => TestBed.resetTestingModule());

  const flush = async () => {
    for (let i = 0; i < 10; i++) await Promise.resolve();
  };

  describe('ViewUiStore.openTerminal', () => {
    it('opens a shell on the given machine in ~ by default, with no dialog', async () => {
      const ui = TestBed.inject(ViewUiStore);
      ui.openTerminal('w2');
      await flush();
      expect(open).toHaveBeenCalledWith('w2', '~');
      expect(ui.sessionRequest()).toBeNull();
    });

    it('passes the requested cwd through to QuickShellService', async () => {
      const ui = TestBed.inject(ViewUiStore);
      ui.openTerminal('w2', '/srv/app');
      await flush();
      expect(open).toHaveBeenCalledWith('w2', '/srv/app');
      expect(ui.sessionRequest()).toBeNull();
    });
  });

  describe('Pipeline', () => {
    function render() {
      const fleet = TestBed.inject(FleetStore);
      fleet.upsertWorker(worker('w1'));
      const ui = TestBed.inject(ViewUiStore);
      ui.fleetLoaded.set(true);
      const fixture = TestBed.createComponent(PipelineRailComponent);
      document.body.appendChild(fixture.nativeElement);
      fixture.detectChanges();
      return { fixture, ui, el: fixture.nativeElement as HTMLElement };
    }

    it('empty state offers Agent chat only (no fleet-wide Terminal button)', () => {
      const { fixture, el } = render();
      expect(el.querySelector('[data-testid="pipeline-terminal"]')).toBeNull();
      fixture.nativeElement.remove();
    });
  });

  describe('Fleet view', () => {
    it('offers a direct one-click Terminal button on online machine rows', async () => {
      const fleet = TestBed.inject(FleetStore);
      fleet.upsertWorker(worker('w2', { name: 'mini-pc' }));
      fleet.upsertWorker(worker('w3', { name: 'offbox', status: 'offline' }));
      const fixture = TestBed.createComponent(FleetViewComponent);
      fixture.detectChanges();
      const el = fixture.nativeElement as HTMLElement;
      const btn = el.querySelector('[data-testid="machine-terminal-mw2"]') as HTMLButtonElement;
      expect(btn).toBeTruthy();
      expect(el.querySelector('[data-testid="machine-terminal-mw3"]')).toBeNull();
      btn.click();
      await flush();
      expect(open).toHaveBeenCalledWith('w2', '~');
    });
  });

  describe('palette', () => {
    function render(url: string) {
      const router = TestBed.inject(Router);
      vi.spyOn(router, 'url', 'get').mockReturnValue(url);
      TestBed.inject(FleetStore).upsertWorker(worker('w2'));
      TestBed.inject(FleetStore).upsertWorker(worker('w3', { status: 'offline' }));
      TestBed.inject(IssueStore).issues.set([tk()]);
      const fixture = TestBed.createComponent(QuickPaletteComponent);
      fixture.detectChanges();
      const cmp = fixture.componentInstance;
      const item = (id: string) => cmp.items().find((i) => i.id === id);
      return { cmp, item, ui: TestBed.inject(ViewUiStore) };
    }

    it('New agent chat… passes the selected issue on Plan', () => {
      const { cmp, item, ui } = render('/plan/ih2n68');
      cmp.run(item('new-chat')!);
      expect(ui.sessionRequest()).toEqual({ kind: 'chat', worker: null, context: { projectId: 'p1', issueId: 't1' } });
    });

    it('finds an issue by any reference the hub resolves, an outdated slug included', () => {
      const { cmp } = render('/plan');
      const issues = (q: string) => {
        cmp.query.set(q);
        return cmp.items().filter((i) => i.group === 'Issues').map((i) => i.id);
      };
      expect(issues('IH2N68-project-first-new')).toEqual(['t-t1']);
      expect(issues('IH2N68-old-slug')).toEqual(['t-t1']);
      expect(issues('ih2n68')).toEqual(['t-t1']);
      expect(issues('IH2N69-old-slug')).toEqual([]);
    });

    it('lists per-online-machine terminal actions instead of generic New terminal / Terminal in a project', async () => {
      const { cmp, item, ui } = render('/fleet/mw2');
      expect(item('new-term')).toBeUndefined();
      expect(item('new-term-project')).toBeUndefined();
      expect(item('term-w3')).toBeUndefined();
      const term = item('term-w2')!;
      expect(term.label).toBe('Open terminal on node-w2');
      cmp.run(term);
      await flush();
      expect(open).toHaveBeenCalledWith('w2', '~');
      expect(ui.sessionRequest()).toBeNull();
    });
  });

  describe('issue panel', () => {
    it('Work on it opens New session with the project, the issue and its repos', async () => {
      TestBed.inject(IssueStore).issues.set([tk()]);
      const fixture = TestBed.createComponent(IssuePanelComponent);
      fixture.componentRef.setInput('issue', tk());
      fixture.detectChanges();
      await fixture.whenStable();
      await new Promise((r) => setTimeout(r, 0));
      fixture.detectChanges();
      const btn = (fixture.nativeElement as HTMLElement).querySelector('[data-testid="issue-work-on-it"]') as HTMLButtonElement;
      expect(btn.textContent).toContain('Work on it');
      btn.click();
      expect(TestBed.inject(ViewUiStore).sessionRequest()).toEqual({ kind: 'chat', worker: null, context: { projectId: 'p1', issueId: 't1', repoIds: ['r1'] } });
    });
  });

  describe('Plan: New task', () => {
    it('passes nothing with no issue open', () => {
      TestBed.inject(IssueStore).loaded.set(true);
      const fixture = TestBed.createComponent(PlanViewComponent);
      fixture.detectChanges();
      ((fixture.nativeElement as HTMLElement).querySelector('[data-testid="new-task"]') as HTMLButtonElement).click();
      expect(TestBed.inject(ViewUiStore).sessionRequest()).toEqual({ kind: 'chat', worker: null, context: {} });
    });
  });

  describe('phone inbox', () => {
    function render() {
      const ui = TestBed.inject(ViewUiStore);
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
    it('Terminal emits startTerminal directly; New Chat stays the dialog', () => {
      const fixture = TestBed.createComponent(MachineDetailModalComponent);
      fixture.componentRef.setInput('worker', worker('w5'));
      const got: string[] = [];
      fixture.componentInstance.startTerminal.subscribe((w) => got.push(`shell:${w.id}`));
      fixture.componentInstance.startChat.subscribe((w) => got.push(`chat:${w.id}`));
      fixture.detectChanges();
      const el = fixture.nativeElement as HTMLElement;
      const main = el.querySelector('[data-testid="machine-terminal"]') as HTMLButtonElement;
      main.click();
      expect(got).toEqual(['shell:w5']);
    });
  });
});

describe('QuickShellService', () => {
  afterEach(() => TestBed.resetTestingModule());

  it('starts a terminal on the requested machine and cwd, and takes control', async () => {
    const createSession = vi.fn(async () => ({ task_id: 'task-9', status: 'queued' }));
    const set = vi.fn(async () => undefined);
    TestBed.configureTestingModule({
      providers: [provideRouter([]), { provide: ApiClientService, useValue: { createSession, setUnauthorizedHandler: vi.fn() } }, { provide: TakeControlService, useValue: { set } }],
    });
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker('w1', { name: 'localhost' }));
    vi.spyOn(fleet, 'refresh').mockResolvedValue();
    vi.spyOn(fleet, 'loadSettings').mockResolvedValue();
    const ok = await TestBed.inject(QuickShellService).open('w1', '/srv/app');
    expect(ok).toBe(true);
    expect(createSession).toHaveBeenCalledWith(
      expect.objectContaining({ worker_selector: { worker_id: 'w1' }, session_kind: 'terminal', agent: 'shell', repo_path: '/srv/app', use_worktree: false, prompt: '' }),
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
    expect(await svc.open('')).toBe(false);
    expect(createSession).not.toHaveBeenCalled();
    expect(await svc.open('w1')).toBe(false);
  });
});
