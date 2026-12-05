import { TestBed } from '@angular/core/testing';
import { ActivatedRoute, convertToParamMap, provideRouter, Router } from '@angular/router';
import { BehaviorSubject } from 'rxjs';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ChatSession, Task, Worker } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { ActivityStore } from '../../core/state/activity.store';
import { OrchestratorStore } from '../../core/state/orchestrator.store';
import { FleetStore } from '../../core/state/fleet.store';
import { WorkItem } from '../../core/state/work-logic';
import { resetTooltipWarmState } from '../../shared/tooltip.directive';
import { WorkViewComponent } from './work-view.component';
import { DONE_FADE_OUT_MS, DONE_HOLD_MS } from './pipeline-logic';
import { PipelineRailComponent } from './pipeline-rail.component';
import { SessionTabComponent } from './session-tab.component';
import { TerminalTabComponent } from './terminal-tab.component';
import { ViewUiStore } from '../view-ui.store';
import { QuickShellService } from '../quick-shell.service';
import { WORK_TABS_KEY, WorkTabsStore } from './work-tabs.store';
import {
  TAB_LABEL_MAX,
  disambiguateTabLabels,
  sessionTabLabel,
  sessionTabTooltip,
  truncateTabLabel,
} from './work-tab-labels';

function workItem(over: Partial<WorkItem> = {}): WorkItem {
  return {
    id: 'task-1',
    sid: 'tp11j6',
    kind: 'task',
    sessionKind: 'agent',
    title: 'Fix login redirect',
    agent: 'claude',
    workerId: 'w1',
    machine: 'bocaminipc',
    projectKey: 'p:syre',
    projectName: 'syre',
    status: 'running',
    column: 'running',
    control: 'AUTO',
    live: true,
    occupiesSlot: true,
    stale: false,
    observed: false,
    origin: 'direct',
    goal: 'Fix login redirect',
    now: 'Working',
    questions: 0,
    hasChanges: false,
    createdAt: '2026-11-30T00:00:00Z',
    updatedAt: '2026-11-30T00:00:00Z',
    ...over,
  };
}

describe('work-tab-labels (SYR-54VXE)', () => {
  it('agent tabs show only the session title without the agent name', () => {
    expect(sessionTabLabel(workItem({ agent: 'claude', title: 'Fix login redirect' }))).toBe('Fix login redirect');
    expect(sessionTabLabel(workItem({ agent: 'claude', title: 'claude · syre' }))).toBe('syre');
    expect(
      sessionTabLabel(
        workItem({
          kind: 'chat',
          sessionKind: 'chat',
          agent: 'codex',
          title: 'codex chat',
          projectName: 'syre',
        }),
      ),
    ).toBe('syre');
    expect(
      sessionTabLabel(
        workItem({
          observed: true,
          agent: 'claude',
          title: 'syre',
          projectName: 'syre',
        }),
      ),
    ).toBe('syre');
  });

  it('terminal tabs keep the machine name without repeating it', () => {
    expect(
      sessionTabLabel(
        workItem({
          sessionKind: 'terminal',
          agent: 'shell',
          machine: 'bocaminipc',
          title: 'bocaminipc terminal',
        }),
      ),
    ).toBe('bocaminipc');
    expect(
      sessionTabLabel(
        workItem({
          sessionKind: 'terminal',
          agent: 'shell',
          machine: 'bocaminipc',
          title: 'syre',
        }),
      ),
    ).toBe('bocaminipc · syre');
    expect(
      sessionTabLabel(
        workItem({
          sessionKind: 'terminal',
          agent: 'shell',
          machine: '',
          title: 'shell terminal',
        }),
      ),
    ).toBe('shell terminal');
  });

  it('cuts long labels at 30 characters with an ellipsis', () => {
    const longTitle = 'Refactor the session tab label formatting for all agent sessions';
    const cut = truncateTabLabel(longTitle);
    expect(cut.length).toBeLessThanOrEqual(TAB_LABEL_MAX);
    expect(cut.endsWith('…')).toBe(true);
    expect(sessionTabLabel(workItem({ title: longTitle }))).toBe(cut);
  });

  it('builds a hover tooltip with the full title, uppercase ID, machine and agent', () => {
    const fullTitle =
      'Refactor the session tab label formatting so every agent session shows what it is doing clearly';
    const it = workItem({
      sid: 'tp11j6',
      machine: 'bocaminipc',
      agent: 'claude',
      title: fullTitle.slice(0, 59) + '…',
      task: {
        id: 'task-1',
        sid: 'tp11j6',
        worker_id: 'w1',
        agent: 'claude',
        title: fullTitle,
        prompt: '',
        status: 'running',
        created_at: '2026-11-30T00:00:00Z',
      } as Task,
    });
    expect(sessionTabTooltip(it)).toBe(`${fullTitle}\nTP11J6 · bocaminipc · claude`);
  });

  it('adds the short uppercase ID only to open tabs that share a label', () => {
    const tabs = disambiguateTabLabels([
      { id: 'orchestrator', sid: '', label: 'Orchestrator' },
      { id: '1', sid: 'tp11j6', label: 'syre' },
      { id: '2', sid: 't9k2m1', label: 'syre' },
      { id: '3', sid: 'tabc12', label: 'Unique title' },
      { id: '4', sid: 'c111aa', label: 'Refactor the session tab labe…' },
      { id: '5', sid: 'c222bb', label: 'Refactor the session tab labe…' },
    ]);
    expect(tabs.map((t) => t.label)).toEqual([
      'Orchestrator',
      'syre · TP11J6',
      'syre · T9K2M1',
      'Unique title',
      'Refactor the session tab labe… · C111AA',
      'Refactor the session tab labe… · C222BB',
    ]);
  });
});

describe('WorkViewComponent session tabs (SYR-54VXE)', () => {
  const worker: Worker = {
    id: 'w1',
    sid: 'mw1',
    name: 'bocaminipc',
    host_group: 'lab',
    os: 'linux',
    arch: 'amd64',
    isolation: 'host',
    permission_mode: 'full_access',
    agents: ['claude', 'codex', 'shell'],
    tags: {},
    max_concurrent: 4,
    status: 'online',
    last_seen_at: '2026-11-30T00:00:00Z',
  } as Worker;

  const task = (id: string, sid: string, over: Partial<Task> = {}): Task =>
    ({
      id,
      sid,
      worker_id: 'w1',
      agent: 'claude',
      title: 'Fix login',
      prompt: '',
      status: 'running',
      origin: 'direct',
      created_at: '2026-11-30T00:00:00Z',
      ...over,
    }) as Task;

  beforeEach(() => {
    localStorage.removeItem(WORK_TABS_KEY);
    resetTooltipWarmState();
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        {
          provide: ApiClientService,
          useValue: {
            setUnauthorizedHandler: vi.fn(),
            getLoadHistory: vi.fn(async () => {
              throw new Error('none');
            }),
            getWorkspaceFolders: vi.fn(async () => ({ folders: [] })),
            listChatSessions: vi.fn(async () => ({ sessions: [] })),
            listTasks: vi.fn(async () => ({ tasks: [] })),
          },
        },
      ],
    });
  });

  afterEach(() => {
    localStorage.removeItem('syre.path-roots.v1');
    document.querySelectorAll('.sy-tooltip').forEach((n) => n.remove());
    TestBed.resetTestingModule();
  });

  it('renders agent tabs without the agent name, keeps machine on terminals, truncates with tooltip, and disambiguates duplicates', () => {
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    const longA = 'Implement session tab labels without repeating the agent name anywhere';
    const longB = 'Implement session tab labels without repeating the agent name in chats';
    fleet.upsertTask(task('t1', 'tp11j6', { agent: 'claude', title: longA }));
    fleet.upsertTask(task('t2', 't9k2m1', { agent: 'codex', title: longB }));
    fleet.upsertTask(
      task('t3', 'tsh001', { agent: 'shell', session_kind: 'terminal', title: '' }),
    );
    TestBed.inject(OrchestratorStore).sessions.set([
      {
        id: 'c1',
        sid: 'cab12c',
        backend: 'agent',
        agent: 'claude',
        worker_id: 'w1',
        title: 'Review release notes',
        status: 'idle',
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      } as ChatSession,
    ]);

    const tabStore = TestBed.inject(WorkTabsStore);
    tabStore.add('t1');
    tabStore.add('t2');
    tabStore.add('t3');
    tabStore.add('c1');

    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    const tabText = (attr: string) =>
      el.querySelector(`[data-tab="${attr}"] [role="tab"]`)?.textContent?.trim() ?? '';

    // Two long agent tabs with colliding truncated prefixes get disambiguated with uppercase SIDs, without agent names.
    const t1Label = tabText('tp11j6');
    const t2Label = tabText('t9k2m1');
    expect(t1Label).toMatch(/… · TP11J6$/);
    expect(t2Label).toMatch(/… · T9K2M1$/);
    expect(t1Label.toLowerCase()).not.toContain('claude');
    expect(t2Label.toLowerCase()).not.toContain('codex');

    // Terminal tab keeps machine name.
    expect(tabText('tsh001')).toBe('bocaminipc');

    // Agent chat tab shows only its title, not the agent name.
    expect(tabText('cab12c')).toBe('Review release notes');
    expect(tabText('cab12c').toLowerCase()).not.toContain('claude');

    // Hovering a long tab shows the full title, uppercase ID, machine and agent in its tooltip.
    const t1Btn = el.querySelector('[data-tab="tp11j6"] [role="tab"]') as HTMLButtonElement;
    const tipId = t1Btn.getAttribute('aria-describedby');
    expect(tipId).toBeTruthy();
    const tip = document.getElementById(tipId!)!;
    expect(tip.classList.contains('sy-tooltip-multiline')).toBe(true);
    expect(tip.textContent).toBe(`${longA}\nTP11J6 · bocaminipc · claude`);
  });

  it('names a docked file tab by its file name and tooltips the absolute path', () => {
    const roots = {
      home: '/Users/bsant',
      cwd: '/Users/bsant/src/oss/syre',
      roots: [{ path: '/Users/bsant/src/oss/syre', name: 'syre' }],
    };
    localStorage.setItem('syre.path-roots.v1', JSON.stringify({ 'chats:c1': roots }));
    const api = TestBed.inject(ApiClientService) as unknown as { getPathRoots: ReturnType<typeof vi.fn> };
    api.getPathRoots = vi.fn(async () => roots);

    const long = 'a-very-long-file-name-that-would-have-been-shortened-in-the-middle.ts';
    const tabStore = TestBed.inject(WorkTabsStore);
    tabStore.addFile('k1', {
      source: { scope: 'chats', id: 'c1' },
      path: '/Users/bsant/src/oss/syre/web/src/app/shared/file-viewer/file-viewer.component.ts',
      mode: 'file',
    });
    tabStore.addFile('k2', {
      source: null,
      path: '/tmp/file-viewer.component.ts',
      mode: 'file',
    });
    tabStore.addFile('k3', {
      source: { scope: 'chats', id: 'c1' },
      path: 'web/src/main.ts',
      mode: 'file',
    });
    tabStore.addFile('k4', {
      source: null,
      path: `/tmp/${long}`,
      mode: 'file',
    });

    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const tab = (key: string) => el.querySelector(`[data-tab="file-${key}"] [role="tab"]`) as HTMLButtonElement;
    const label = (key: string) => tab(key).textContent?.trim() ?? '';
    const tip = (key: string) => document.getElementById(tab(key).getAttribute('aria-describedby')!)!.textContent;

    // Same basename twice: both stay the file name. The tooltip tells them apart.
    expect(label('k1')).toBe('file-viewer.component.ts');
    expect(label('k2')).toBe('file-viewer.component.ts');
    expect(label('k1')).not.toContain('syre');
    expect(tip('k1')).toBe('/Users/bsant/src/oss/syre/web/src/app/shared/file-viewer/file-viewer.component.ts');
    expect(tip('k2')).toBe('/tmp/file-viewer.component.ts');

    // A relative path is named by its file and the tooltip is resolved against the session cwd.
    expect(label('k3')).toBe('main.ts');
    expect(tip('k3')).toBe('/Users/bsant/src/oss/syre/web/src/main.ts');

    // A long name is kept whole in the text and truncated at the end by the tab, not by cutting directories in.
    expect(label('k4')).toBe(long);
    expect(tab('k4').querySelector('span')?.classList.contains('truncate')).toBe(true);
    expect(label('k4')).not.toContain('tmp');
  });

  it('uses crown.svg for the Orchestrator tab icon', () => {
    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    const cmdTab = el.querySelector('[data-tab="orchestrator"] [role="tab"]') as HTMLButtonElement;
    const img = cmdTab.querySelector('img');
    expect(img).toBeTruthy();
    expect(img?.getAttribute('src')).toBe('crown.svg');
    expect(img?.getAttribute('alt')).toBe('');
    expect(cmdTab.querySelector('app-icon')).toBeNull();
    expect(cmdTab.classList.contains('sy-work-tab-orchestrator')).toBe(true);
  });

  it('pins the Orchestrator tab to the left of the scroll-left button and outside the scroll viewport', () => {
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    fleet.upsertTask(task('t1', 'tp11j6', { title: 'First task' }));
    fleet.upsertTask(task('t2', 't9k2m1', { title: 'Second task' }));

    const tabStore = TestBed.inject(WorkTabsStore);
    tabStore.add('t1');
    tabStore.add('t2');

    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    const strip = el.querySelector('[data-testid="work-tabs"]') as HTMLElement;
    const tablist = strip.querySelector('[role="tablist"]') as HTMLElement;
    const execTab = strip.querySelector('[data-tab="orchestrator"] [role="tab"]') as HTMLElement;
    const viewport = strip.querySelector('.sy-tab-viewport') as HTMLElement;

    // Orchestrator lives in the pinned tablist outside the scrollable viewport; other tabs live inside the viewport and are aria-owned by the tablist.
    expect(tablist.contains(execTab)).toBe(true);
    expect(viewport.contains(execTab)).toBe(false);
    expect(tablist.getAttribute('aria-owns')).toBe('sy-ctab-t1 sy-ctab-t2');
    expect(viewport.querySelector('#sy-ctab-t1')).toBeTruthy();
    expect(viewport.querySelector('#sy-ctab-t2')).toBeTruthy();
    // Tablist still owns no non-tab buttons (close/scroll/new).
    expect(tablist.querySelectorAll('button:not([role="tab"])').length).toBe(0);

    // When overflowing, DOM order is: pinned Orchestrator, Scroll tabs left (<), viewport, Scroll tabs right (>).
    fixture.componentInstance.tabsOverflow.set(true);
    fixture.detectChanges();
    const children = Array.from(strip.children);
    const leftBtn = strip.querySelector('button[aria-label="Scroll tabs left"]') as HTMLElement;
    const rightBtn = strip.querySelector('button[aria-label="Scroll tabs right"]') as HTMLElement;
    expect(children.indexOf(tablist)).toBeLessThan(children.indexOf(leftBtn));
    expect(children.indexOf(leftBtn)).toBeLessThan(children.indexOf(viewport));
    expect(children.indexOf(viewport)).toBeLessThan(children.indexOf(rightBtn));
  });

  it('tabs overflow when they are wider than their viewport, whatever else the row holds', () => {
    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    const strip = (fixture.nativeElement as HTMLElement).querySelector('[data-testid="work-tabs"]') as HTMLElement;
    const viewport = strip.querySelector('.sy-tab-viewport') as HTMLElement;
    const track = viewport.firstElementChild as HTMLElement;
    const size = (el: HTMLElement, prop: 'clientWidth' | 'offsetWidth', px: number) =>
      Object.defineProperty(el, prop, { configurable: true, get: () => px });
    // A 600px row: the pinned Orchestrator tab (100px) and the fleet capacity pill (200px)
    // leave the viewport 300px; 350px of tabs overflow it.
    size(strip, 'clientWidth', 600);
    size(strip.querySelector('[role="tablist"]') as HTMLElement, 'offsetWidth', 100);
    size(viewport, 'clientWidth', 300);
    size(track, 'offsetWidth', 350);
    const view = fixture.componentInstance;
    view.updateTabOverflow();
    expect(view.tabsOverflow()).toBe(true);
    fixture.detectChanges();
    // With the arrows shown (24px each) the viewport is 252px; the tabs still need them.
    for (const b of Array.from(strip.querySelectorAll<HTMLElement>(':scope > .sy-tab-scroll'))) size(b, 'offsetWidth', 24);
    size(viewport, 'clientWidth', 252);
    view.updateTabOverflow();
    expect(view.tabsOverflow()).toBe(true);
    // Tabs that fit the room without the arrows turn them off.
    size(track, 'offsetWidth', 290);
    view.updateTabOverflow();
    expect(view.tabsOverflow()).toBe(false);
  });

  it('Command + button directly opens New agent chat and Orchestrator header has no Terminal button (SYR-82KQ8)', () => {
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    const ui = TestBed.inject(ViewUiStore);
    ui.fleetLoaded.set(true);

    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelector('[data-testid="chat-new-terminal"]')).toBeNull();
    expect(el.querySelector('[data-testid="work-new-terminal"]')).toBeNull();
    const plus = el.querySelector('[data-testid="work-new"]') as HTMLButtonElement;
    plus.click();
    expect(ui.sessionRequest()).toEqual({ kind: 'chat', worker: null });
  });

  it('TerminalTabComponent renders minimal machine/cwd chrome without agent session controls (SYR-82KQ8)', () => {
    const it = workItem({
      id: 'sh1',
      sid: 'tsh001',
      kind: 'task',
      sessionKind: 'terminal',
      agent: 'shell',
      machine: 'bocaminipc',
      workerId: 'w1',
      live: true,
      task: task('sh1', 'tsh001', { agent: 'shell', session_kind: 'terminal', workdir: '/srv/app' }),
    });
    const fixture = TestBed.createComponent(TerminalTabComponent);
    fixture.componentRef.setInput('item', it);
    let closed = 0;
    fixture.componentInstance.closeTab.subscribe(() => closed++);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    expect(el.querySelector('[data-testid="terminal-strip"]')).toBeTruthy();
    expect(el.querySelector('[data-testid="terminal-machine"]')?.textContent?.trim()).toBe('bocaminipc');
    expect(el.querySelector('[data-testid="terminal-cwd"]')?.textContent?.trim()).toBe('/srv/app');
    expect(el.querySelector('[data-testid="session-strip"]')).toBeNull();
    expect(el.querySelector('[data-testid="take-control"]')).toBeNull();
    (el.querySelector('[data-testid="terminal-close"]') as HTMLButtonElement).click();
    expect(closed).toBe(1);
  });

  it('SessionTabComponent offers a one-click Terminal button on agent chats scoped to worker_id and cwd (SYR-82KQ8)', () => {
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    const open = vi.spyOn(TestBed.inject(QuickShellService), 'open').mockResolvedValue(true);

    const it = workItem({
      id: 'c1',
      sid: 'cab12c',
      kind: 'chat',
      sessionKind: 'chat',
      agent: 'claude',
      machine: 'bocaminipc',
      workerId: 'w1',
      chat: {
        id: 'c1',
        sid: 'cab12c',
        backend: 'agent',
        agent: 'claude',
        worker_id: 'w1',
        cwd: '/srv/repo',
        title: 'Review release notes',
        status: 'idle',
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      } as ChatSession,
    });
    const fixture = TestBed.createComponent(SessionTabComponent);
    fixture.componentRef.setInput('item', it);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;

    const btn = el.querySelector('[data-testid="session-open-terminal"]') as HTMLButtonElement;
    expect(btn).toBeTruthy();
    expect(btn.disabled).toBe(false);
    btn.click();
    expect(open).toHaveBeenCalledWith('w1', '/srv/repo');
  });

  it('automatically removes a terminal tab when its shell exits and keeps finished agent tabs', () => {
    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    fleet.upsertTask(task('a1', 'tag001', { agent: 'claude', status: 'running', title: 'Agent work' }));
    fleet.upsertTask(task('sh1', 'tsh001', { agent: 'shell', session_kind: 'terminal', status: 'idle', title: '' }));
    fleet.upsertTask(task('sh2', 'tsh002', { agent: 'shell', session_kind: 'terminal', status: 'running', title: '' }));

    const tabStore = TestBed.inject(WorkTabsStore);
    tabStore.add('a1');
    tabStore.addTerminal('sh1');
    tabStore.addTerminal('sh2');

    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-tab="tsh001"]')).toBeTruthy();
    expect(el.querySelector('[data-tab="tsh002"]')).toBeTruthy();

    // Terminal 1 exits cleanly from idle; terminal 2 fails; agent finishes.
    fleet.upsertTask(task('sh1', 'tsh001', { agent: 'shell', session_kind: 'terminal', status: 'completed', title: '' }));
    fleet.upsertTask(task('sh2', 'tsh002', { agent: 'shell', session_kind: 'terminal', status: 'failed', title: '' }));
    fleet.upsertTask(task('a1', 'tag001', { agent: 'claude', status: 'completed', title: 'Agent work' }));
    fixture.detectChanges();

    expect(tabStore.ids()).toEqual(['a1']);
    expect(el.querySelector('[data-tab="tsh001"]')).toBeNull();
    expect(el.querySelector('[data-tab="tsh002"]')).toBeNull();
    expect(el.querySelector('[data-tab="tag001"]')).toBeTruthy();
  });

  it('closes the active terminal tab on exit and navigates to its neighbour without re-adding it', () => {
    const paramMap$ = new BehaviorSubject(convertToParamMap({ sid: 'tsh001' }));
    const queryParamMap$ = new BehaviorSubject(convertToParamMap({}));
    TestBed.overrideProvider(ActivatedRoute, {
      useValue: {
        paramMap: paramMap$.asObservable(),
        queryParamMap: queryParamMap$.asObservable(),
      },
    });

    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    fleet.upsertTask(task('a1', 'tag001', { agent: 'claude', status: 'running', title: 'Agent work' }));
    fleet.upsertTask(task('sh1', 'tsh001', { agent: 'shell', session_kind: 'terminal', status: 'idle', title: '' }));

    const tabStore = TestBed.inject(WorkTabsStore);
    tabStore.add('a1');
    tabStore.addTerminal('sh1');

    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, 'navigate').mockResolvedValue(true);

    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    expect(tabStore.ids()).toEqual(['a1', 'sh1']);

    // Shell exits while its tab is active (and before router.navigate settles).
    fleet.upsertTask(task('sh1', 'tsh001', { agent: 'shell', session_kind: 'terminal', status: 'completed', title: '' }));
    fixture.detectChanges();

    expect(tabStore.ids()).toEqual(['a1']);
    expect(fixture.nativeElement.querySelector('[data-tab="tsh001"]')).toBeNull();
    expect(navSpy).toHaveBeenCalledWith(['/work', 'tag001']);
  });

  it('drops already-exited terminal tabs on load and redirects if navigated to directly', () => {
    const paramMap$ = new BehaviorSubject(convertToParamMap({ sid: 'tsh001' }));
    const queryParamMap$ = new BehaviorSubject(convertToParamMap({}));
    TestBed.overrideProvider(ActivatedRoute, {
      useValue: {
        paramMap: paramMap$.asObservable(),
        queryParamMap: queryParamMap$.asObservable(),
      },
    });

    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    fleet.upsertTask(task('sh1', 'tsh001', { agent: 'shell', session_kind: 'terminal', status: 'canceled', title: '' }));

    const tabStore = TestBed.inject(WorkTabsStore);
    tabStore.addTerminal('sh1');

    const router = TestBed.inject(Router);
    const navSpy = vi.spyOn(router, 'navigate').mockResolvedValue(true);

    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();

    expect(tabStore.ids()).toEqual([]);
    expect(fixture.nativeElement.querySelector('[data-tab="tsh001"]')).toBeNull();
    expect(fixture.nativeElement.querySelector('sy-terminal-tab')).toBeNull();
    expect(navSpy).toHaveBeenCalledWith(['/work']);
  });

  it('holds Pipeline done checkmark and settlement tooltip for 1 minute then fades into idle', () => {
    vi.useFakeTimers();
    try {
      const base = Date.parse('2026-12-03T18:00:00Z');
      vi.setSystemTime(base);

      const fleet = TestBed.inject(FleetStore);
      fleet.upsertWorker({
        ...worker,
        metrics: { cpu_percent: 5, mem_used_mb: 1, mem_total_mb: 2, loadavg: 0, open_chats: ['c-done'] },
      });
      TestBed.inject(OrchestratorStore).sessions.set([
        {
          id: 'c-done',
          sid: 'cdone1',
          backend: 'agent',
          agent: 'claude',
          worker_id: 'w1',
          title: 'Refactor settlement timer',
          status: 'done',
          created_at: new Date(base - 600_000).toISOString(),
          updated_at: new Date(base).toISOString(),
        } as ChatSession,
      ]);
      const settlement = 'Updated the Pipeline row lifecycle and verified all unit tests pass.';
      TestBed.inject(ActivityStore).apply({
        chat_id: 'c-done',
        worker_id: 'w1',
        state: 'done',
        settlement,
        source: 'stream',
        since: new Date(base).toISOString(),
        at: new Date(base).toISOString(),
      });

      const fixture = TestBed.createComponent(PipelineRailComponent);
      fixture.detectChanges();
      const el = fixture.nativeElement as HTMLElement;

      // Immediately after completion: green done badge + settlement text + wrapped multiline tooltip.
      const row = el.querySelector('[data-work-item="cdone1"]') as HTMLElement;
      expect(row.getAttribute('data-state')).toBe('done');
      expect(row.querySelector('.sy-sp-badge[data-badge="done"]')?.textContent?.trim()).toBe('✓');
      const nowEl = row.querySelector('[data-testid="live-now"]') as HTMLElement;
      expect(nowEl.textContent).toContain(`Done · ${settlement}`);
      const tipId = nowEl.getAttribute('aria-describedby');
      expect(tipId).toBeTruthy();
      const tip = document.getElementById(tipId!)!;
      expect(tip.classList.contains('sy-tooltip-multiline')).toBe(true);
      expect(tip.querySelector('.sy-tooltip-title')?.textContent).toBe('Done');
      expect(tip.querySelector('.sy-tooltip-text')?.textContent).toBe(settlement);

      // At 59 s: still holding done with no fade class.
      vi.advanceTimersByTime(DONE_HOLD_MS - 1_000);
      fixture.detectChanges();
      expect(row.getAttribute('data-state')).toBe('done');
      expect(nowEl.getAttribute('data-done-fading')).toBeNull();

      // At 60 s: enters the fade-out phase (checkmark and settlement text fade out).
      vi.advanceTimersByTime(1_000);
      fixture.detectChanges();
      expect(row.getAttribute('data-state')).toBe('done');
      expect(nowEl.getAttribute('data-done-fading')).toBe('true');
      expect(row.querySelector('sy-spinner')?.classList.contains('sy-sp-done-fading')).toBe(true);

      // After fade-out completes: replaced by idle look and tooltip removed.
      vi.advanceTimersByTime(DONE_FADE_OUT_MS);
      fixture.detectChanges();
      expect(row.getAttribute('data-state')).toBe('idle');
      expect(row.querySelector('.sy-sp-badge[data-badge="done"]')).toBeNull();
      expect(nowEl.textContent).toContain('idle · last turn 1m ago');
      expect(nowEl.getAttribute('aria-describedby')).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('keeps prompt drafts isolated across open agent chat tabs on the same machine and repo', async () => {
    sessionStorage.clear();
    const paramMap$ = new BehaviorSubject(convertToParamMap({ sid: 'caaa11' }));
    const queryParamMap$ = new BehaviorSubject(convertToParamMap({}));
    TestBed.overrideProvider(ActivatedRoute, {
      useValue: {
        paramMap: paramMap$.asObservable(),
        queryParamMap: queryParamMap$.asObservable(),
      },
    });
    const sessions: ChatSession[] = [
      {
        id: 'chat-1',
        sid: 'caaa11',
        backend: 'agent',
        agent: 'claude',
        worker_id: 'w1',
        account_id: 'claude',
        model: 'sonnet',
        cwd: '/src/syre',
        title: 'syre',
        status: 'idle',
        created_at: '2026-11-30T00:00:00Z',
        updated_at: '2026-11-30T00:00:00Z',
      } as ChatSession,
      {
        id: 'chat-2',
        sid: 'cbbb22',
        backend: 'agent',
        agent: 'claude',
        worker_id: 'w1',
        account_id: 'claude',
        model: 'sonnet',
        cwd: '/src/syre',
        title: 'syre',
        status: 'idle',
        created_at: '2026-11-30T00:01:00Z',
        updated_at: '2026-11-30T00:01:00Z',
      } as ChatSession,
    ];
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, unknown>;
    api['getChatEvents'] = vi.fn(async () => ({ events: [], total: 0 }));
    api['listChatSessions'] = vi.fn(async () => ({ sessions }));

    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    TestBed.inject(OrchestratorStore).sessions.set(sessions);

    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;

    // Type a draft in tab 1.
    const ta1 = el.querySelector('#sy-cpanel-chat-1 [data-testid="composer-input"]') as HTMLTextAreaElement;
    expect(ta1).toBeTruthy();
    ta1.value = 'only for tab 1';
    ta1.dispatchEvent(new Event('input'));
    fixture.detectChanges();

    // Switch directly to tab 2: must be a fresh tab with an empty prompt.
    paramMap$.next(convertToParamMap({ sid: 'cbbb22' }));
    fixture.detectChanges();
    await fixture.whenStable();
    await new Promise((r) => setTimeout(r));
    fixture.detectChanges();
    const ta2 = el.querySelector('#sy-cpanel-chat-2 [data-testid="composer-input"]') as HTMLTextAreaElement;
    expect(ta2).toBeTruthy();
    expect(ta2).not.toBe(ta1);
    expect(ta2.value).toBe('');

    // Switch back to tab 1: its unsent draft is restored.
    paramMap$.next(convertToParamMap({ sid: 'caaa11' }));
    fixture.detectChanges();
    await fixture.whenStable();
    await new Promise((r) => setTimeout(r));
    fixture.detectChanges();
    const ta1Again = el.querySelector('#sy-cpanel-chat-1 [data-testid="composer-input"]') as HTMLTextAreaElement;
    expect(ta1Again).toBeTruthy();
    expect(ta1Again.value).toBe('only for tab 1');
    sessionStorage.clear();
  });

  it('offers Rename in chat tab context menus, renames in place on the tab, and supports /rename', async () => {
    const paramMap$ = new BehaviorSubject(convertToParamMap({ sid: 'cren1' }));
    const queryParamMap$ = new BehaviorSubject(convertToParamMap({}));
    TestBed.overrideProvider(ActivatedRoute, {
      useValue: {
        paramMap: paramMap$.asObservable(),
        queryParamMap: queryParamMap$.asObservable(),
      },
    });
    const chat: ChatSession = {
      id: 'chat-ren',
      sid: 'cren1',
      provider: '',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      account_id: 'claude',
      model: 'sonnet',
      cwd: '/src/syre',
      title: 'New chat',
      title_source: 'default',
      status: 'idle',
      created_at: '2026-11-30T00:00:00Z',
      updated_at: '2026-11-30T00:00:00Z',
    };
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, unknown>;
    api['getChatEvents'] = vi.fn(async () => ({ events: [], total: 0 }));
    api['listChatSessions'] = vi.fn(async () => ({ sessions: [chat] }));
    const renameApi = vi.fn(async (_id: string, title: string) => ({ ...chat, title, title_source: 'user' }));
    api['renameChatSession'] = renameApi;

    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    const orch = TestBed.inject(OrchestratorStore);
    orch.sessions.set([chat]);

    const fixture = TestBed.createComponent(WorkViewComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    const cmp = fixture.componentInstance;
    const el = fixture.nativeElement as HTMLElement;

    // Context menu: Orchestrator cannot be renamed; chat tab can.
    const ctxEv = new MouseEvent('contextmenu');
    const execMenu = cmp.tabMenuFor(cmp.orchestratorTab())(ctxEv) ?? [];
    expect(execMenu.some((e) => !('type' in e) && e.id === 'tab-rename')).toBe(false);
    const chatTab = cmp.scrollableTabs().find((t) => t.id === 'chat-ren')!;
    const chatMenu = cmp.tabMenuFor(chatTab)(ctxEv) ?? [];
    const renameEntry = chatMenu.find((e) => !('type' in e) && e.id === 'tab-rename');
    expect(renameEntry).toBeTruthy();

    // Triggering Rename opens an inline input in place on the tab strip.
    if (renameEntry && !('type' in renameEntry)) renameEntry.action();
    fixture.detectChanges();
    const input = el.querySelector('[data-testid="tab-rename-input"]') as HTMLInputElement;
    expect(input).toBeTruthy();
    expect(input.value).toBe('New chat');

    // Backspace/Delete inside the inline input does NOT close the tab.
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Delete', bubbles: true }));
    fixture.detectChanges();
    expect(cmp.scrollableTabs().some((t) => t.id === 'chat-ren')).toBe(true);

    // Escape cancels without calling the API.
    input.value = 'Discarded name';
    input.dispatchEvent(new Event('input'));
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="tab-rename-input"]')).toBeNull();
    expect(renameApi).not.toHaveBeenCalled();

    // Enter commits the rename in place and updates the tab label.
    cmp.startTabRename('chat-ren');
    fixture.detectChanges();
    const input2 = el.querySelector('[data-testid="tab-rename-input"]') as HTMLInputElement;
    input2.value = 'Fix tab titles';
    input2.dispatchEvent(new Event('input'));
    input2.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await fixture.whenStable();
    fixture.detectChanges();
    expect(renameApi).toHaveBeenCalledWith('chat-ren', 'Fix tab titles');
    expect(el.querySelector('[data-testid="tab-rename-input"]')).toBeNull();
    expect(cmp.scrollableTabs().find((t) => t.id === 'chat-ren')?.label).toBe('Fix tab titles');

    // Bare /rename in the chat composer triggers in-place rename on the tab itself.
    const ta = el.querySelector('#sy-cpanel-chat-ren [data-testid="composer-input"]') as HTMLTextAreaElement;
    expect(ta).toBeTruthy();
    ta.value = '/rename';
    ta.dispatchEvent(new Event('input'));
    ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    fixture.detectChanges();
    const input3 = el.querySelector('[data-testid="tab-rename-input"]') as HTMLInputElement;
    expect(input3).toBeTruthy();
    expect(input3.value).toBe('Fix tab titles');

    // /rename <title> renames immediately without needing to interact with the tab input.
    cmp.cancelTabRename();
    fixture.detectChanges();
    ta.value = '/rename Shipped via slash';
    ta.dispatchEvent(new Event('input'));
    ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await fixture.whenStable();
    fixture.detectChanges();
    expect(renameApi).toHaveBeenCalledWith('chat-ren', 'Shipped via slash');
    expect(cmp.scrollableTabs().find((t) => t.id === 'chat-ren')?.label).toBe('Shipped via slash');
  });

  it('focuses the prompt textarea on tab switch only when pinned to the bottom, and preserves tablist arrow focus', async () => {
    const paramMap$ = new BehaviorSubject(convertToParamMap({}));
    const queryParamMap$ = new BehaviorSubject(convertToParamMap({}));
    TestBed.overrideProvider(ActivatedRoute, {
      useValue: {
        paramMap: paramMap$.asObservable(),
        queryParamMap: queryParamMap$.asObservable(),
      },
    });
    const orchChat: ChatSession = {
      id: 'chat-exec',
      sid: 'cexec1',
      provider: '',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      account_id: 'claude',
      model: 'sonnet',
      cwd: '/src/syre',
      title: 'Orchestrator',
      status: 'idle',
      fleet_tools: true,
      created_at: '2026-11-30T00:00:00Z',
      updated_at: '2026-11-30T00:00:00Z',
    };
    const agentChat: ChatSession = {
      id: 'chat-tab1',
      sid: 'ctab11',
      provider: '',
      backend: 'agent',
      agent: 'claude',
      worker_id: 'w1',
      account_id: 'claude',
      model: 'sonnet',
      cwd: '/src/syre',
      title: 'Worker chat',
      status: 'idle',
      created_at: '2026-11-30T00:00:00Z',
      updated_at: '2026-11-30T00:00:00Z',
    };
    const api = TestBed.inject(ApiClientService) as unknown as Record<string, unknown>;
    api['getChatEvents'] = vi.fn(async () => ({ events: [], total: 0 }));
    api['listChatSessions'] = vi.fn(async () => ({ sessions: [orchChat, agentChat] }));
    api['getChatWorkFolder'] = vi.fn(async () => ({ effective: '' }));
    api['getWorkspaceFolders'] = vi.fn(async () => ({ effective: '', total: 0, suggestions: [] }));
    api['getChatScope'] = vi.fn(async () => ({ chat_id: 'chat-exec', scope: { all: true } }));

    vi.spyOn(TestBed.inject(Router), 'navigate').mockResolvedValue(true);

    const fleet = TestBed.inject(FleetStore);
    fleet.upsertWorker(worker);
    const orch = TestBed.inject(OrchestratorStore);
    orch.sessions.set([orchChat, agentChat]);
    orch.activeSessionId.set(orchChat.id);
    TestBed.inject(WorkTabsStore).add(agentChat.id);

    const fixture = TestBed.createComponent(WorkViewComponent);
    document.body.appendChild(fixture.nativeElement);
    try {
      fixture.detectChanges();
      await fixture.whenStable();
      const el = fixture.nativeElement as HTMLElement;

      // Switching from Orchestrator to an agent chat tab focuses the agent tab's prompt textarea.
      paramMap$.next(convertToParamMap({ sid: 'ctab11' }));
      fixture.detectChanges();
      await fixture.whenStable();
      const agentTa = el.querySelector('#sy-cpanel-chat-tab1 [data-testid="composer-input"]') as HTMLTextAreaElement;
      expect(agentTa).toBeTruthy();
      expect(document.activeElement).toBe(agentTa);

      // Switching back to Orchestrator when pinned to bottom focuses Orchestrator's prompt textarea.
      paramMap$.next(convertToParamMap({}));
      fixture.detectChanges();
      await fixture.whenStable();
      const orchTa = el.querySelector('#sy-cpanel-orchestrator [data-testid="composer-input"]') as HTMLTextAreaElement;
      expect(orchTa).toBeTruthy();
      expect(document.activeElement).toBe(orchTa);

      // If Orchestrator is scrolled up (paused / not stuck), switching back must NOT focus its prompt.
      const chatView = (fixture.componentInstance as unknown as { chatView: () => { transcriptView: () => { stuck: { set: (v: boolean) => void } } | undefined } | undefined }).chatView();
      chatView?.transcriptView()?.stuck.set(false);
      paramMap$.next(convertToParamMap({ sid: 'ctab11' }));
      fixture.detectChanges();
      await fixture.whenStable();
      const orchTabBtn = el.querySelector('#sy-ctab-orchestrator') as HTMLButtonElement;
      orchTabBtn.focus();
      paramMap$.next(convertToParamMap({}));
      fixture.detectChanges();
      await fixture.whenStable();
      expect(document.activeElement).not.toBe(orchTa);

      // Arrow-keying along the tab strip keeps focus on the tab button instead of jumping into the prompt.
      chatView?.transcriptView()?.stuck.set(true);
      orchTabBtn.focus();
      orchTabBtn.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
      paramMap$.next(convertToParamMap({ sid: 'ctab11' }));
      fixture.detectChanges();
      await fixture.whenStable();
      const agentTabBtn = el.querySelector('#sy-ctab-chat-tab1') as HTMLButtonElement;
      expect(document.activeElement).toBe(agentTabBtn);
    } finally {
      fixture.destroy();
    }
  });
});
