import { provideRouter } from '@angular/router';
import { TestBed } from '@angular/core/testing';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { Project, Issue, IssueKind, IssueStatus } from '../../core/models/syre.models';
import { ApiClientService } from '../../core/services/api-client.service';
import { FleetStore } from '../../core/state/fleet.store';
import { IssueStore } from '../../core/state/issue.store';
import { NewIssueDialogComponent } from './new-issue-dialog.component';
import { IssuePanelComponent } from './issue-panel.component';
import { PlanViewComponent } from './plan-view.component';
import { deriveSlugPreview } from '../../core/models/issue-label';

const proj = (id: string, name: string, extra: Partial<Project> = {}): Project => ({
  id,
  sid: `p${id}`,
  name,
  is_default: false,
  created_at: '2026-11-25T00:00:00Z',
  ...extra,
});

function issue(partial: Partial<Issue> & Pick<Issue, 'id' | 'title'> & { kind?: IssueKind; status?: IssueStatus }): Issue {
  return {
    sid: partial.sid ?? partial.id,
    slug: deriveSlugPreview(partial.title),
    project_id: 'proj',
    kind: 'feature',
    body: '',
    acceptance: [],
    labels: [],
    priority: 'P2',
    status: 'ready',
    created_at: '2026-11-25T00:00:00Z',
    updated_at: '2026-11-25T00:00:00Z',
    ...partial,
  };
}

describe('PlanViewComponent board', () => {
  let api: Record<string, ReturnType<typeof vi.fn>>;

  beforeEach(() => {
    localStorage.removeItem('syre.plan.view');
    localStorage.removeItem('syre.plan.lanes');
    api = {
      getIssue: vi.fn(async (id: string) => ({ issue: issue({ id, title: id }), blocked_by: [], repo_bindings: [] })),
      listIssueComments: vi.fn(async () => ({ comments: [] })),
      listIssueAttempts: vi.fn(async () => ({ attempts: [] })),
      getIssuePacket: vi.fn(async () => ({ packet: {}, text: '', tokens: 0 })),
      updateIssue: vi.fn(),
      createIssue: vi.fn(),
      addIssueEdge: vi.fn(),
      putIssueRepo: vi.fn(),
    };
    TestBed.configureTestingModule({
      imports: [PlanViewComponent],
      providers: [provideRouter([]), { provide: ApiClientService, useValue: api }],
    });
  });

  function boardOf(issues: Issue[], edges: { issue_id: string; blocked_by_id: string }[] = []) {
    const fleet = TestBed.inject(FleetStore);
    fleet.projects.set([proj('proj', 'Billing', { is_default: true })]);
    const store = TestBed.inject(IssueStore);
    store.issues.set(issues);
    store.edges.set(edges.map((e) => ({ ...e, created_at: '' })));
    store.loaded.set(true);
    const fixture = TestBed.createComponent(PlanViewComponent);
    fixture.detectChanges();
    return { fixture, store, el: fixture.nativeElement as HTMLElement };
  }

  it('hides backlog until asked, dims a blocked queued card, and shows the lane rollup', () => {
    const epic = issue({ id: 'epic', sid: 'iep1c1', title: 'Checkout', kind: 'epic', status: 'backlog' });
    const a = issue({ id: 'a', sid: 'ta', title: 'Schema', parent_id: 'epic', status: 'ready' });
    const b = issue({ id: 'b', sid: 'tb', title: 'Store', parent_id: 'epic', status: 'ready' });
    const later = issue({ id: 'c', sid: 'tc', title: 'Later', parent_id: 'epic', status: 'backlog' });
    const { fixture, el } = boardOf([epic, a, b, later], [{ issue_id: 'b', blocked_by_id: 'a' }]);

    const headers = [...el.querySelectorAll('[data-column]')].map((n) => n.getAttribute('data-column'));
    expect(headers).toEqual(['queued', 'running', 'awaiting_decision', 'review', 'done']);
    expect(el.querySelector('[data-lane="Expedite"]')).toBeTruthy();
    expect(el.querySelector('[data-lane="Checkout"] [data-testid="lane-rollup"]')?.textContent).toBe('0/3 · 0 running · 1 blocked');
    expect(el.querySelector('[data-card="tc"]')).toBeNull();

    const blocked = el.querySelector('[data-card="tb"]') as HTMLElement;
    expect(blocked.getAttribute('data-blocked')).toBe('true');
    expect(blocked.classList.contains('sy-work-card-blocked')).toBe(true);
    expect(blocked.querySelector('[data-testid="blocker-chip"]')?.textContent).toContain('blocked by TA');
    expect(blocked.closest('[data-cell]')?.getAttribute('data-cell')).toBe('queued');

    (el.querySelector('[data-testid="show-backlog"]') as HTMLButtonElement).click();
    fixture.detectChanges();
    expect(el.querySelector('[data-card="tc"]')).toBeTruthy();
    expect([...el.querySelectorAll('[data-column]')].map((n) => n.getAttribute('data-column'))).toContain('backlog');
  });

  it('switches swimlanes and clears the blocked chip when the blocker is done', () => {
    const epic = issue({ id: 'epic', sid: 'iep1c1', title: 'Checkout', kind: 'epic', status: 'backlog' });
    const a = issue({ id: 'a', sid: 'ta', title: 'Schema', parent_id: 'epic' });
    const b = issue({ id: 'b', sid: 'tb', title: 'Store', parent_id: 'epic' });
    const { fixture, store, el } = boardOf([epic, a, b], [{ issue_id: 'b', blocked_by_id: 'a' }]);
    expect((el.querySelector('[data-testid="lane-by"]') as HTMLSelectElement).value).toBe('epic');

    const select = el.querySelector('[data-testid="lane-by"]') as HTMLSelectElement;
    select.value = 'project';
    select.dispatchEvent(new Event('change'));
    fixture.detectChanges();
    expect(el.querySelector('[data-lane="Billing"]')).toBeTruthy();
    expect(el.querySelector('[data-lane="Checkout"]')).toBeNull();

    store.upsert({ ...a, status: 'done', updated_at: '2026-11-25T01:00:00Z' });
    fixture.detectChanges();
    const card = el.querySelector('[data-card="tb"]') as HTMLElement;
    expect(card.hasAttribute('data-blocked')).toBe(false);
    expect(card.querySelector('[data-testid="blocker-chip"]')).toBeNull();
    expect(el.querySelector('[data-card="ta"]')?.closest('[data-cell]')?.getAttribute('data-cell')).toBe('done');
  });
});

describe('NewIssueDialogComponent', () => {
  let api: { createIssue: ReturnType<typeof vi.fn>; putIssueRepo: ReturnType<typeof vi.fn>; addIssueEdge: ReturnType<typeof vi.fn>; updateIssue: ReturnType<typeof vi.fn> };

  beforeEach(() => {
    api = {
      createIssue: vi.fn(async (req: Partial<Issue> & { title: string }) =>
        issue({ id: 'n1', sid: 'tn1', title: req.title, kind: req.kind, status: req.status, project_id: req.project_id, parent_id: req.parent_id, priority: req.priority, acceptance: req.acceptance ?? [] }),
      ),
      putIssueRepo: vi.fn(async () => ({ issue_id: 'n1', repo_id: 'r1' })),
      addIssueEdge: vi.fn(async () => ({ issue_id: 'n1', blocked_by_id: 'a', created_at: '' })),
      updateIssue: vi.fn(async (_id: string, patch: Partial<Issue>) => issue({ id: 'n1', sid: 'tn1', title: 'bound', ...patch })),
    };
    TestBed.configureTestingModule({
      imports: [NewIssueDialogComponent],
      providers: [{ provide: ApiClientService, useValue: api }],
    });
    TestBed.inject(FleetStore).projects.set([proj('p1', 'Billing', { is_default: true })]);
  });

  async function open(): Promise<{ fixture: ReturnType<TestBed['createComponent']>; el: HTMLElement }> {
    const fixture = TestBed.createComponent(NewIssueDialogComponent);
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement };
  }

  function setInput(el: HTMLElement, testId: string, value: string): void {
    const input = el.querySelector(`[data-testid="${testId}"]`) as HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement;
    input.value = value;
    input.dispatchEvent(new Event('input'));
    input.dispatchEvent(new Event('change'));
  }

  it('creates a ready feature with acceptance lines', async () => {
    const { fixture, el } = await open();
    setInput(el, 'nt-title', 'Land the schema');
    setInput(el, 'nt-acceptance', 'columns exist\n\nblocked chip shows');
    fixture.detectChanges();
    (el.querySelector('[data-testid="nt-submit"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(api.createIssue).toHaveBeenCalledWith(
      expect.objectContaining({
        project_id: 'p1',
        kind: 'feature',
        title: 'Land the schema',
        status: 'ready',
        priority: 'P2',
        acceptance: [
          { text: 'columns exist', done: false },
          { text: 'blocked chip shows', done: false },
        ],
      }),
    );
  });

  it('sends the slug and external ID as typed, and shows the hub\'s error when one is refused', async () => {
    const { fixture, el } = await open();
    setInput(el, 'nt-title', 'Retry auth on 401');
    fixture.detectChanges();
    // The placeholder previews the slug the hub derives from the title.
    expect((el.querySelector('[data-testid="nt-slug"]') as HTMLInputElement).placeholder).toBe('retry-auth-401');
    setInput(el, 'nt-slug', ' auth-retry ');
    setInput(el, 'nt-external-id', ' PLAT-1043 ');
    api.createIssue.mockRejectedValueOnce(new Error('duplicate record: external_id "PLAT-1043" already exists in project'));
    fixture.detectChanges();
    (el.querySelector('[data-testid="nt-submit"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(api.createIssue).toHaveBeenCalledWith(expect.objectContaining({ title: 'Retry auth on 401', slug: 'auth-retry', external_id: 'PLAT-1043' }));
    expect(el.textContent).toContain('external_id "PLAT-1043" already exists in project');
    // Left empty, neither is sent: the hub derives the slug.
    setInput(el, 'nt-slug', '');
    setInput(el, 'nt-external-id', '');
    fixture.detectChanges();
    (el.querySelector('[data-testid="nt-submit"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    const req = api.createIssue.mock.calls.at(-1)![0] as Partial<Issue>;
    expect(req.slug).toBeUndefined();
    expect(req.external_id).toBeUndefined();
  });

  it('creates an epic in backlog and links a blocker', async () => {
    TestBed.inject(IssueStore).issues.set([
      issue({ id: 'epic', sid: 'iep1c1', title: 'Checkout', kind: 'epic', project_id: 'p1', status: 'backlog' }),
      issue({ id: 'a', sid: 'ta', title: 'Schema', project_id: 'p1' }),
    ]);
    const { fixture, el } = await open();
    setInput(el, 'nt-kind', 'feature');
    setInput(el, 'nt-parent', 'epic');
    setInput(el, 'nt-title', 'Store');
    fixture.detectChanges();
    const box = el.querySelector('[data-testid="nt-blockers"] input') as HTMLInputElement;
    box.checked = true;
    box.dispatchEvent(new Event('change'));
    fixture.detectChanges();
    (el.querySelector('[data-testid="nt-submit"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(api.createIssue).toHaveBeenCalledWith(expect.objectContaining({ kind: 'feature', parent_id: 'epic', status: 'ready', title: 'Store' }));
    expect(api.addIssueEdge).toHaveBeenCalledWith('n1', 'a');
  });

  it('binds a repo before the issue becomes ready', async () => {
    TestBed.inject(FleetStore).repos.set([
      { id: 'r1', sid: 'r1', project_ids: ['p1'], name: 'api', identity: 'remote', remote_url: 'https://example.invalid/api.git', created_at: '' },
    ]);
    const { fixture, el } = await open();
    setInput(el, 'nt-title', 'Bound');
    fixture.detectChanges();
    const box = el.querySelector('[data-testid="nt-repos"] input') as HTMLInputElement;
    box.checked = true;
    box.dispatchEvent(new Event('change'));
    fixture.detectChanges();
    (el.querySelector('[data-testid="nt-submit"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(api.createIssue).toHaveBeenCalledWith(expect.objectContaining({ title: 'Bound', status: 'backlog' }));
    expect(api.putIssueRepo).toHaveBeenCalledWith('n1', 'r1');
    expect(api.updateIssue).toHaveBeenCalledWith('n1', { status: 'ready' });
  });

  it('creates an epic in the backlog with no parent', async () => {
    const { fixture, el } = await open();
    setInput(el, 'nt-kind', 'epic');
    setInput(el, 'nt-title', 'Payments');
    fixture.detectChanges();
    (el.querySelector('[data-testid="nt-submit"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(api.createIssue).toHaveBeenCalledWith(expect.objectContaining({ kind: 'epic', status: 'backlog', title: 'Payments', parent_id: '' }));
  });
});

describe('IssuePanelComponent', () => {
  let api: Record<string, ReturnType<typeof vi.fn>>;
  const current = issue({ id: 'b', sid: 'tb', title: 'Store', body: 'Write the store', acceptance: [{ text: 'edges reject cycles', done: false }] });

  beforeEach(() => {
    api = {
      getIssue: vi.fn(async () => ({ issue: current, blocked_by: [], repo_bindings: [], digest: { status: 'completed', summary: 'landed the schema' } })),
      listIssueComments: vi.fn(async () => ({ comments: [] })),
      listIssueAttempts: vi.fn(async () => ({ attempts: [] })),
      getIssuePacket: vi.fn(async () => ({ packet: {}, text: 'packet preview', tokens: 4 })),
      updateIssue: vi.fn(async (_id: string, patch: Partial<Issue>) => ({ ...current, ...patch, updated_at: '2026-11-25T02:00:00Z' })),
      addIssueEdge: vi.fn(async () => {
        throw new Error('cycle');
      }),
    };
    TestBed.configureTestingModule({
      imports: [IssuePanelComponent],
      providers: [provideRouter([]), { provide: ApiClientService, useValue: api }],
    });
    TestBed.inject(IssueStore).issues.set([current, issue({ id: 'a', sid: 'ta', title: 'Schema' })]);
  });

  async function open() {
    const fixture = TestBed.createComponent(IssuePanelComponent);
    fixture.componentRef.setInput('issue', current);
    fixture.detectChanges();
    await fixture.whenStable();
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement };
  }

  it('shows the issue and moves it when the status changes', async () => {
    const { fixture, el } = await open();
    expect(api['getIssue']).toHaveBeenCalledWith('b');
    expect(fixture.componentInstance.digest()?.summary).toBe('landed the schema');
    expect(el.querySelector('[data-testid="issue-panel"]')?.getAttribute('data-issue')).toBe('tb');
    expect(el.querySelector('[data-testid="issue-body"]')?.textContent).toContain('Write the store');
    expect(el.querySelector('[data-testid="issue-acceptance"]')?.textContent).toContain('edges reject cycles');
    expect(el.querySelector('[data-testid="issue-digest"]')?.textContent).toContain('landed the schema');
    expect(el.querySelector('[data-testid="issue-attempts"]')?.textContent).toContain('No attempts yet.');
    expect(el.querySelector('[data-testid="issue-packet"]')?.textContent).toContain('packet preview');

    const status = el.querySelector('[data-testid="issue-status"]') as HTMLSelectElement;
    status.value = 'done';
    status.dispatchEvent(new Event('change'));
    fixture.detectChanges();
    (el.querySelector('[data-testid="issue-move"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    expect(api['updateIssue']).toHaveBeenCalledWith('b', { status: 'done' });
    expect(el.querySelector('[data-testid="issue-syre-changed"]')).toBeNull();
  });

  it('says when the latest run changed .syre/ and needs approval', async () => {
    const fixture = TestBed.createComponent(IssuePanelComponent);
    fixture.componentRef.setInput('issue', { ...current, status: 'review', syre_changed: true });
    fixture.detectChanges();
    const note = (fixture.nativeElement as HTMLElement).querySelector('[data-testid="issue-syre-changed"]');
    expect(note?.textContent).toContain('base commit');
  });

  it('lists attempts under the digest', async () => {
    api['listIssueAttempts'] = vi.fn(async () => ({
      attempts: [
        {
          id: 'a1',
          task_id: 't1',
          attempt: 1,
          machine: 'bocabox',
          worker_id: 'w1',
          agent: 'claude',
          model: 'opus',
          duration_s: 42,
          status: 'failed',
          failure_category: 'verify',
          verify_exit: 1,
          verify_failed: 3,
        },
        {
          id: 'a2',
          task_id: 't1',
          attempt: 2,
          worker_id: 'w2',
          agent: 'mock',
          duration_s: 5,
          status: 'review',
          verify_exit: 0,
        },
      ],
    }));
    const { fixture, el } = await open();
    expect(api['listIssueAttempts']).toHaveBeenCalledWith('b');
    const table = el.querySelector('[data-testid="issue-attempts"]');
    expect(table?.textContent).toContain('bocabox');
    expect(table?.textContent).toContain('claude/opus');
    expect(table?.textContent).toContain('42s');
    expect(table?.textContent).toContain('failed/verify');
    expect(table?.textContent).toContain('fail 3');
    expect(table?.textContent).toContain('w2');
    expect(table?.textContent).toContain('pass');
    const digest = el.querySelector('[data-testid="issue-digest"]');
    expect(digest && table && (digest.compareDocumentPosition(table) & Node.DOCUMENT_POSITION_FOLLOWING)).toBeTruthy();
    fixture.detectChanges();
  });

  it('fetches a capped diff only after View diff is clicked', async () => {
    api['inspectIssue'] = vi.fn(async () => ({
      text: 'diff body',
      truncated: true,
      next_offset: 200,
      note: 'truncated; call inspect again with offset=200',
    }));
    const { fixture, el } = await open();
    expect(api['inspectIssue']).not.toHaveBeenCalled();
    expect(el.querySelector('[data-testid="issue-diff"]')).toBeNull();

    (el.querySelector('[data-testid="view-diff"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(api['inspectIssue']).toHaveBeenCalledWith('b', { kind: 'diff', repo: undefined, max_lines: 200, offset: 0 });
    expect(el.querySelector('[data-testid="issue-diff"]')?.textContent).toContain('diff body');
    expect(el.querySelector('[data-testid="diff-note"]')?.textContent).toContain('offset=200');

    (el.querySelector('[data-testid="diff-more"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(api['inspectIssue']).toHaveBeenLastCalledWith('b', { kind: 'diff', repo: undefined, max_lines: 200, offset: 200 });
    expect(el.querySelector('[data-testid="issue-diff"]')?.textContent).toContain('diff bodydiff body');
  });

  it('saves the slug and external ID, and keeps what was typed when the hub refuses it', async () => {
    const { fixture, el } = await open();
    const slug = el.querySelector('[data-testid="issue-slug-input"]') as HTMLInputElement;
    const ext = el.querySelector('[data-testid="issue-external-id-input"]') as HTMLInputElement;
    expect(slug.value).toBe('store');
    api['updateIssue'].mockRejectedValueOnce(new Error('duplicate record: external_id "PLAT-1" already exists in project'));
    ext.value = 'PLAT-1';
    ext.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    (el.querySelector('[data-testid="issue-identity-save"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(api['updateIssue']).toHaveBeenLastCalledWith('b', { external_id: 'PLAT-1' });
    expect(el.querySelector('[data-testid="issue-error"]')?.textContent).toContain('already exists in project');
    expect((el.querySelector('[data-testid="issue-external-id-input"]') as HTMLInputElement).value).toBe('PLAT-1');

    ext.value = 'PLAT-2';
    ext.dispatchEvent(new Event('input'));
    slug.value = 'store-edges';
    slug.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    (el.querySelector('[data-testid="issue-identity-save"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(api['updateIssue']).toHaveBeenLastCalledWith('b', { slug: 'store-edges', external_id: 'PLAT-2' });
    expect(el.querySelector('[data-testid="issue-error"]')).toBeNull();
    expect(fixture.componentInstance.slugDraft()).toBe('store-edges');
    expect(fixture.componentInstance.externalIdDraft()).toBe('PLAT-2');

    // An empty slug is refused before it reaches the hub.
    slug.value = '';
    slug.dispatchEvent(new Event('input'));
    fixture.detectChanges();
    await fixture.componentInstance.saveIdentity();
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="issue-error"]')?.textContent).toContain('Slug is required');
    expect(api['updateIssue']).toHaveBeenCalledTimes(2);
  });

  it('shows a cycle error when adding a blocker fails', async () => {
    const { fixture, el } = await open();
    const pick = el.querySelector('[data-testid="add-blocker"]') as HTMLSelectElement;
    pick.value = 'a';
    pick.dispatchEvent(new Event('change'));
    fixture.detectChanges();
    (el.querySelector('[data-testid="add-blocker-btn"]') as HTMLButtonElement).click();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(el.querySelector('[data-testid="blocker-error"]')?.textContent).toContain('cycle');
  });
});
