import { Component, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { By } from '@angular/platform-browser';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { Issue, Worker } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { IssueStore } from '../../core/state/issue.store';
import { WorkContextComponent } from './work-context.component';
import { WorkContext, WorkContextSelection } from './work-context-logic';

const facts = (checkouts: { path: string; remote_url: string }[] = []) => ({
  cpu_cores: 8,
  ram_total_mb: 1,
  swap_total_mb: 0,
  swap_used_mb: 0,
  disk_total_gb: 100,
  disk_free_gb: 18,
  tmp_is_tmpfs: false,
  is_wsl: false,
  is_container: false,
  is_mac_container: false,
  is_vm: false,
  checkouts,
});
const worker = (id: string, name: string, checkouts: { path: string; remote_url: string }[] = []): Worker => ({
  id,
  sid: id,
  name,
  host_group: 'default',
  os: 'darwin',
  arch: 'arm64',
  isolation: 'host',
  permission_mode: 'full_access',
  agents: ['shell'],
  tags: {},
  status: 'online',
  last_seen_at: '',
  facts: facts(checkouts),
});
const issue = (over: Partial<Issue>): Issue => ({
  id: 't1',
  sid: 'ih2n68',
  slug: 'project-first-new',
  project_id: 'p1',
  kind: 'feature',
  title: 'Project-first New session flow',
  acceptance: [],
  labels: [],
  priority: 'P2',
  status: 'ready',
  created_at: '',
  updated_at: '',
  ...over,
});

@Component({
  standalone: true,
  imports: [WorkContextComponent],
  template: `<sy-work-context [context]="context()" defaultWorkerId="w-studio" (selectionChange)="sel = $event" />`,
})
class Host {
  readonly context = signal<Partial<WorkContext>>({});
  sel: WorkContextSelection | null = null;
}

describe('WorkContextComponent', () => {
  let getIssue: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    getIssue = vi.fn(async (id: string) => ({ issue: issue({ id }), blocked_by: [], repo_bindings: id === 't1' ? [{ issue_id: 't1', repo_id: 'r1' }] : [] }));
    TestBed.configureTestingModule({ providers: [{ provide: ApiClientService, useValue: { getIssue, setUnauthorizedHandler: vi.fn() } }] });
    const fleet = TestBed.inject(FleetStore);
    fleet.projects.set([
      { id: 'p1', sid: 'p1', name: 'Syre', is_default: false, created_at: '' },
      { id: 'p2', sid: 'p2', name: 'jk', is_default: false, created_at: '' },
    ]);
    fleet.repos.set([
      { id: 'r1', sid: 'r1', project_ids: ['p1'], name: 'syre', identity: 'remote', remote_url: 'github.com/acme/syre', created_at: '' },
      { id: 'r2', sid: 'r2', project_ids: ['p1'], name: 'syre-web', identity: 'remote', remote_url: 'github.com/acme/syre-web', created_at: '' },
      { id: 'r3', sid: 'r3', project_ids: ['p2'], name: 'jk', identity: 'remote', remote_url: 'github.com/acme/jk', created_at: '' },
    ]);
    fleet.upsertWorker(worker('w-studio', 'studio'));
    fleet.upsertWorker(worker('w-boca', 'bocabox', [{ path: '/src/syre', remote_url: 'https://github.com/acme/syre.git' }]));
    fleet.tasks.set([{ id: 'x', sid: 'x', project_id: 'p1', created_at: '2026-11-27' } as never]);
    TestBed.inject(IssueStore).issues.set([
      issue({}),
      issue({ id: 't2', sid: 'ibg01x', slug: 'flaky-proctree-test', kind: 'bug', title: 'Flaky proctree test' }),
    ]);
  });

  afterEach(() => TestBed.resetTestingModule());

  async function setup(context: Partial<WorkContext> = {}) {
    const fixture = TestBed.createComponent(Host);
    fixture.componentInstance.context.set(context);
    document.body.appendChild(fixture.nativeElement);
    const render = async () => {
      fixture.detectChanges();
      await fixture.whenStable();
      await new Promise((r) => setTimeout(r, 0));
      fixture.detectChanges();
    };
    await render();
    const el = fixture.nativeElement as HTMLElement;
    const $ = <T extends Element = HTMLElement>(sel: string) => el.querySelector(sel) as T;
    const type = async (sel: string, value: string, enter = false) => {
      const input = $<HTMLInputElement>(sel);
      input.value = value;
      input.dispatchEvent(new Event('input'));
      if (enter) input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter' }));
      await render();
    };
    return { fixture, el, $, render, type, sel: () => fixture.componentInstance.sel! };
  }

  it('with nothing known: asks project (the most recent one first), work item and repo; no branch yet', async () => {
    const { $, sel } = await setup();
    expect($('[data-testid="wc-summary"]')).toBeNull();
    expect($<HTMLSelectElement>('[data-testid="wc-project"]').value).toBe('p1');
    expect($('[data-testid="wc-work"]')).toBeTruthy();
    expect($('[data-testid="wc-repo-syre"]')).toBeTruthy();
    expect($('[data-testid="wc-repo-syre-web"]')).toBeTruthy();
    expect($('[data-testid="wc-branch"]')).toBeNull();
    expect(sel()).toMatchObject({ projectId: 'p1', repoIds: [], cwd: '~', workerId: 'w-studio', problem: '' });
  });

  it('No project: no work item, a folder (home by default), a plain shell', async () => {
    const { $, render, sel } = await setup({ projectId: '' });
    expect($('[data-testid="wc-summary-project"]').textContent?.trim()).toBe('No project');
    expect($('[data-testid="wc-work-row"]')).toBeNull();
    expect($('[data-testid="wc-repo-row"]')).toBeTruthy();
    expect(sel()).toMatchObject({ projectId: '', repoIds: [], paths: [], cwd: '~' });
    $<HTMLButtonElement>('[data-testid="wc-summary-project"]').click();
    await render();
    expect($('[data-testid="wc-project"]')).toBeTruthy();
  });

  it('picking an issue fills its repo binding, the branch, and the machine with a checkout', async () => {
    const { $, render, type, sel } = await setup({ projectId: 'p1' });
    await type('[data-testid="wc-work"]', 'proctree');
    expect($('[data-testid="wc-work-ibg01x"]')).toBeTruthy();
    expect($('[data-testid="wc-work-ih2n68"]')).toBeNull();
    await type('[data-testid="wc-work"]', 'IH2N68', true);
    await render();
    expect(getIssue).toHaveBeenCalledWith('t1');
    expect(sel()).toMatchObject({ issueId: 't1', repoIds: ['r1'], branch: 'feat/ih2n68-project-first-new', workerId: 'w-boca', cwd: '/src/syre', problem: '' });
    expect($<HTMLInputElement>('[data-testid="wc-branch"]').value).toBe('feat/ih2n68-project-first-new');
  });

  it('a new task: its line as the work item and a slug of it as the branch', async () => {
    const { $, type, sel } = await setup({ projectId: 'p1' });
    await type('[data-testid="wc-work"]', 'Fix the flaky proctree test');
    $<HTMLButtonElement>('[data-testid="wc-new-task"]').click();
    await type('[data-testid="wc-repo-input"]', 'syre', true);
    expect(sel()).toMatchObject({ newTaskTitle: 'Fix the flaky proctree test', repoIds: ['r1'], branch: 'fix-the-flaky-proctree-test' });
    expect($('[data-testid="wc-work-picked"]').textContent).toContain('Fix the flaky proctree test');
  });

  it('from an issue: everything on the summary line; editing the project asks again', async () => {
    const { $, el, render, sel } = await setup({ issueId: 't1' });
    const labels = () => Array.from(el.querySelectorAll('[data-testid^="wc-summary-"]')).map((b) => b.textContent?.trim());
    expect(labels()).toEqual(['Syre', 'IH2N68-project-first-new Project-first New session flow', 'syre']);
    expect($('[data-testid="wc-project"]')).toBeNull();
    expect($('[data-testid="wc-branch"]')).toBeTruthy();

    $<HTMLButtonElement>('[data-testid="wc-summary-work"]').click();
    await render();
    expect(labels()).toEqual(['Syre', 'syre']);
    expect($('[data-testid="wc-work-picked"]').textContent).toContain('IH2N68-project-first-new');

    $<HTMLButtonElement>('[data-testid="wc-edit"]').click();
    await render();
    const project = $<HTMLSelectElement>('[data-testid="wc-project"]');
    project.value = 'p2';
    project.dispatchEvent(new Event('change'));
    await render();
    expect($('[data-testid="wc-summary"]')).toBeNull();
    expect(sel()).toMatchObject({ projectId: 'p2', issueId: undefined, repoIds: ['r3'] });
  });

  it('a typed ssh://machine/dir picks that machine and folder; an unknown URL says why', async () => {
    const { $, type, sel } = await setup({ projectId: 'p1' });
    await type('[data-testid="wc-repo-input"]', 'https://github.com/acme/other', true);
    expect($('[data-testid="wc-repo-error"]').textContent).toContain("isn't one of Syre's repos");
    await type('[data-testid="wc-repo-input"]', 'ssh://bocabox/~/scratch', true);
    expect(sel()).toMatchObject({ workerId: 'w-boca', paths: ['~/scratch'], cwd: '~/scratch' });
    expect($('[data-testid="wc-path-~/scratch"]')).toBeTruthy();
  });

  describe('on a phone (SYR-F74TA)', () => {
    const origMatchMedia = window.matchMedia;
    beforeEach(() => {
      Object.defineProperty(window, 'matchMedia', {
        writable: true,
        configurable: true,
        value: (query: string) => ({ matches: query.includes('max-width: 767px'), media: query, onchange: null, addListener: vi.fn(), removeListener: vi.fn(), addEventListener: vi.fn(), removeEventListener: vi.fn(), dispatchEvent: vi.fn() }),
      });
    });
    afterEach(() => Object.defineProperty(window, 'matchMedia', { writable: true, configurable: true, value: origMatchMedia }));

    const click = async (s: Awaited<ReturnType<typeof setup>>, sel: string) => {
      const b = s.$<HTMLButtonElement>(sel);
      expect(b, sel).toBeTruthy();
      b.click();
      await s.render();
    };
    const labels = (el: HTMLElement) => Array.from(el.querySelectorAll('[data-testid^="wc-summary-"]')).map((b) => b.textContent?.trim());
    const screen = (el: HTMLElement) => el.querySelector('[data-testid^="wc-screen-"]')?.getAttribute('data-testid');

    it('nothing known: one step per screen, the summary grows, choosing moves on', async () => {
      const s = await setup();
      expect(screen(s.el)).toBe('wc-screen-project');
      expect(s.$('[data-testid="wc-work"]')).toBeNull();
      expect(s.$('[data-testid="wc-where-row"]')).toBeNull();
      expect(s.$('[data-testid="wc-back"]')).toBeNull();
      expect(s.$('[data-testid="wc-summary"]')).toBeNull();

      await click(s, '[data-testid="wc-project-p1"]');
      expect(screen(s.el)).toBe('wc-screen-work');
      expect(labels(s.el)).toEqual(['Syre']);

      await s.type('[data-testid="wc-work"]', 'Fix the flaky proctree test');
      await click(s, '[data-testid="wc-new-task"]');
      expect(screen(s.el)).toBe('wc-screen-repo');
      expect(labels(s.el)).toEqual(['Syre', 'New task: Fix the flaky proctree test']);

      await click(s, '[data-testid="wc-repo-syre"]');
      await click(s, '[data-testid="wc-next"]');
      expect(screen(s.el)).toBe('wc-screen-final');
      expect(labels(s.el)).toEqual(['Syre', 'New task: Fix the flaky proctree test', 'syre']);
      expect(s.$('[data-testid="wc-branch"]')).toBeTruthy();
      expect(s.$('[data-testid="wc-where-row"]')).toBeTruthy();
      expect(s.$('[data-testid="wc-nav"]')).toBeNull();
      expect(s.fixture.debugElement.query(By.directive(WorkContextComponent)).componentInstance.canBack()).toBe(true);
      expect(s.sel()).toMatchObject({ projectId: 'p1', newTaskTitle: 'Fix the flaky proctree test', repoIds: ['r1'], branch: 'fix-the-flaky-proctree-test', workerId: 'w-boca' });
    });

    it('Back returns to the previous screen and takes its part off the summary', async () => {
      const s = await setup();
      await click(s, '[data-testid="wc-project-p1"]');
      await click(s, '[data-testid="wc-next"]');
      expect(screen(s.el)).toBe('wc-screen-repo');
      await click(s, '[data-testid="wc-back"]');
      expect(screen(s.el)).toBe('wc-screen-work');
      expect(labels(s.el)).toEqual(['Syre']);
      await click(s, '[data-testid="wc-back"]');
      expect(screen(s.el)).toBe('wc-screen-project');
      expect(s.$('[data-testid="wc-back"]')).toBeNull();
    });

    it('No project skips the work item: project, folder, then the last screen', async () => {
      const s = await setup();
      await click(s, '[data-testid="wc-project-none"]');
      expect(screen(s.el)).toBe('wc-screen-repo');
      await click(s, '[data-testid="wc-next"]');
      expect(screen(s.el)).toBe('wc-screen-final');
      expect(labels(s.el)).toEqual(['No project', 'Home folder']);
      expect(s.sel()).toMatchObject({ projectId: '', cwd: '~' });
    });

    it('from an issue: straight to the last screen; tapping a part goes back to that step', async () => {
      const s = await setup({ issueId: 't1' });
      expect(screen(s.el)).toBe('wc-screen-final');
      expect(labels(s.el)).toEqual(['Syre', 'IH2N68-project-first-new Project-first New session flow', 'syre']);
      expect(s.$('[data-testid="wc-edit"]')).toBeNull();

      await click(s, '[data-testid="wc-summary-work"]');
      expect(screen(s.el)).toBe('wc-screen-work');
      // The repo the entry point gave stays answered.
      expect(labels(s.el)).toEqual(['Syre', 'syre']);
      await click(s, '[data-testid="wc-next"]');
      // The repo was implied by the issue's one binding: still skipped.
      expect(screen(s.el)).toBe('wc-screen-final');

      await click(s, '[data-testid="wc-summary-repo"]');
      expect(screen(s.el)).toBe('wc-screen-repo');
      expect(s.$('[data-testid="wc-repo-syre"]')?.getAttribute('aria-pressed')).toBe('true');
    });

    it('no checkout of the repo on the machine: the folder is asked on the last screen, beside why', async () => {
      const s = await setup({ projectId: 'p1', repoIds: ['r2'], workerId: 'w-studio' });
      expect(screen(s.el)).toBe('wc-screen-work');
      await click(s, '[data-testid="wc-next"]');
      expect(screen(s.el)).toBe('wc-screen-final');
      expect(s.$('[data-testid="wc-repo-row"]')).toBeTruthy();
      expect(s.$('[data-testid="wc-where-hint"]').textContent).toContain('No checkout of syre-web on studio');
      expect(labels(s.el)).toEqual(['Syre']);
      await s.type('[data-testid="wc-repo-input"]', '~/src/syre-web', true);
      expect(s.sel()).toMatchObject({ problem: '', cwd: '~/src/syre-web' });
      expect(s.$('[data-testid="wc-repo-row"]')).toBeNull();
      expect(labels(s.el)).toEqual(['Syre', 'syre-web, ~/src/syre-web']);
    });

    it('an issue with one repo binding skips the repo screen', async () => {
      const s = await setup({ projectId: 'p1' });
      expect(screen(s.el)).toBe('wc-screen-work');
      await s.type('[data-testid="wc-work"]', 'IH2N68', true);
      await s.render();
      expect(screen(s.el)).toBe('wc-screen-final');
      expect(labels(s.el)).toEqual(['Syre', 'IH2N68-project-first-new Project-first New session flow', 'syre']);
    });
  });

  it('a repo with no checkout on the machine is a problem until a folder is typed', async () => {
    const { type, sel } = await setup({ projectId: 'p1', repoIds: ['r2'], workerId: 'w-studio' });
    expect(sel().problem).toContain('No checkout of syre-web on studio');
    await type('[data-testid="wc-repo-input"]', '~/src/syre-web', true);
    expect(sel()).toMatchObject({ problem: '', cwd: '~/src/syre-web', repoIds: ['r2'] });
  });
});
