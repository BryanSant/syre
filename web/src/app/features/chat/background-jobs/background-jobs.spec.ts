import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { SessionActivity } from '../../../core/models/activity.models';
import { ApiClientService } from '../../../core/services/api-client.service';
import { ConfirmDialogService } from '../../../shared/confirm-dialog/confirm-dialog.service';
import { BackgroundJobsComponent } from './background-jobs.component';
import { ActivityNode } from '../../../core/models/activity.models';
import { JOB_LINGER_MS, elapsedText, endedWord, jobRows, jobSteps, jobsSummary, mergeJobs, procOf, visibleJobs } from './background-jobs-logic';

const NOW = Date.parse('2026-11-29T16:00:00Z');
const iso = (ms: number) => new Date(ms).toISOString();

const activity = (o: Partial<SessionActivity> = {}): SessionActivity => ({ chat_id: 'c1', state: 'working', since: iso(NOW), at: iso(NOW), ...o });

const job = (id: string, o: Partial<ActivityNode> = {}): ActivityNode => ({
  id,
  kind: 'shell',
  state: 'running',
  started_at: iso(NOW - 60_000),
  since: iso(NOW - 60_000),
  ...o,
});
const shell = (pid: number, o: Partial<ActivityNode> = {}): ActivityNode =>
  job(`pid:${pid}`, { command: `cmd ${pid}`, state: 'idle', pid, proc_started_at: iso(NOW - pid * 1000), started_at: iso(NOW - pid * 1000), source: 'process', ...o });
const agent = (id: string, o: Partial<ActivityNode> = {}): ActivityNode =>
  job(id, { kind: 'subagent', title: `Agent ${id}`, state: 'working', started_at: iso(NOW - 2000), since: iso(NOW - 2000), ...o });

describe('background jobs logic', () => {
  it('keeps first places, adds new jobs last, and lets a finished job linger before it leaves', () => {
    const a = jobRows(activity({ nodes: [shell(1), agent('x')] }), NOW);
    const b = mergeJobs(a, jobRows(activity({ nodes: [shell(2), shell(1)] }), NOW), NOW + 1000);
    expect(b.map((r) => `${r.kind}:${r.state}`)).toEqual(['shell:idle', 'subagent:ended', 'shell:idle']);
    expect(b[1].word).toBe('finished');
    expect(b[2].job.pid).toBe(2);
    const c = mergeJobs(b, jobRows(activity({ nodes: [shell(2)] }), NOW), NOW + 2000);
    expect(c.find((r) => r.job.pid === 1)?.word).toBe('exited');
    expect(c.find((r) => r.kind === 'subagent')).toBeTruthy();
    const d = mergeJobs(c, jobRows(activity({ nodes: [shell(2)] }), NOW), NOW + 1000 + JOB_LINGER_MS);
    expect(d.map((r) => r.kind)).toEqual(['shell', 'shell']);
    const t = NOW + 2000 + 2 * JOB_LINGER_MS;
    const e = mergeJobs(d, [], t);
    expect(e.map((r) => r.state)).toEqual(['ended']);
    expect(mergeJobs(e, [], t + JOB_LINGER_MS)).toEqual([]);
  });

  it('keeps the start a sub-agent was first seen with when its state changes', () => {
    const a = jobRows(activity({ nodes: [agent('x', { started_at: iso(NOW - 60_000) })] }), NOW);
    const b = mergeJobs(a, jobRows(activity({ nodes: [agent('x', { state: 'speaking', started_at: iso(NOW) })] }), NOW), NOW);
    expect(b[0].startedAt).toBe(NOW - 60_000);
    expect(b[0].word).toBe('outputting');
  });

  it('shows three rows, live ones first, and counts the rest', () => {
    const rows = jobRows(activity({ nodes: [shell(5), shell(4), shell(3), shell(2, { state: 'running' })] }), NOW);
    const v = visibleJobs(rows, false);
    expect(v.hidden).toBe(1);
    expect(v.shown.map((r) => r.job.pid)).toEqual([5, 4, 2]);
    expect(visibleJobs(rows, true).shown).toHaveLength(4);
  });

  it('lists the tree depth-first, each node under its parent, and drops a node whose parent is missing', () => {
    const err = vi.spyOn(console, 'error').mockImplementation(() => undefined);
    const rows = jobRows(
      activity({
        nodes: [
          agent('sub'),
          shell(9, { parent_id: 'sub', state: 'running' }),
          job('srv', { kind: 'server', command: 'npx @playwright/mcp@latest', pid: 30 }),
          agent('nested', { parent_id: 'sub' }),
          agent('lost', { parent_id: 'gone' }),
        ],
      }),
      NOW,
    );
    expect(rows.map((r) => `${r.job.id}@${r.depth}`)).toEqual(['sub@0', 'pid:9@1', 'nested@1', 'srv@0']);
    expect(rows.find((r) => r.job.id === 'srv')?.state).toBe('server');
    expect(err).toHaveBeenCalled();
  });

  it('never shows an age from an unknown start (Go zero time)', () => {
    const [r] = jobRows(activity({ nodes: [shell(3, { started_at: '0001-01-01T00:00:00Z' })] }), NOW);
    expect(r.startKnown).toBe(false);
  });

  it('summarises and times jobs in words', () => {
    const rows = jobRows(activity({ nodes: [shell(1, { state: 'running' }), shell(2), agent('a')] }), NOW);
    expect(jobsSummary(rows)).toBe('1 agent · 2 shells, 1 running');
    expect(jobsSummary([])).toBe('Nothing running');
    expect([8_000, 192_000, 2 * 3600_000 + 5 * 60_000, 3 * 86400_000].map(elapsedText)).toEqual(['8s', '3m 12s', '2h 5m', '3d']);
  });
});

describe('background jobs from activity.nodes', () => {
  it('makes one row per reported job, in their order, with readable titles and results', () => {
    const rows = jobRows(
      activity({
        nodes: [
          job('tb', { command: 'go test ./...', summary: 'running Go tests', pid: 41, proc_started_at: iso(NOW - 59_000) }),
          job('ta', { kind: 'subagent', title: 'Survey code', state: 'working', label: 'Search: SetShells' }),
          job('tf', { command: 'make e2e', state: 'failed', exit_code: 2, ended_at: iso(NOW - 1000) }),
          job('pid:42:1', { command: 'npx ng serve', state: 'idle', source: 'process' }),
        ],
      }),
      NOW,
    );
    expect(rows.map((r) => [r.key, r.title, r.line, r.state, r.word])).toEqual([
      ['job:tb', 'running Go tests', 'go test ./...', 'busy', 'running'],
      ['job:ta', 'Survey code', 'Search: SetShells', 'working', 'working'],
      ['job:tf', 'make e2e', '', 'ended', 'failed (exit 2)'],
      ['job:pid:42:1', 'npx ng serve', '', 'idle', 'idle'],
    ]);
    expect(rows[2].failed).toBe(true);
    expect(procOf(rows[0])).toEqual({ pid: 41, startedAt: iso(NOW - 59_000), command: 'go test ./...' });
    expect(procOf(rows[1])).toBeNull();
  });

  it('words a finished job by its kind and exit code', () => {
    expect(endedWord({ kind: 'shell', state: 'done', exit_code: 0 })).toBe('exited 0');
    expect(endedWord({ kind: 'shell', state: 'failed' })).toBe('failed');
    expect(endedWord({ kind: 'agent', state: 'done' })).toBe('finished');
    expect(endedWord({ kind: 'agent', state: 'killed' })).toBe('stopped');
  });

  it('lets a job that arrives finished linger from when it finished', () => {
    const rows = jobRows(activity({ nodes: [job('tb', { state: 'done', exit_code: 0, ended_at: iso(NOW - 2000) })] }), NOW);
    expect(mergeJobs([], rows, NOW)).toHaveLength(1);
    expect(mergeJobs([], rows, NOW - 2000 + JOB_LINGER_MS)).toHaveLength(0);
  });

  it('lists a sub-agent’s latest steps with their state', () => {
    const ev = (seq: number, o: object) => ({ chat_id: '', seq, at: iso(NOW), ...o }) as never;
    const { steps, hidden } = jobSteps(
      [
        ev(1, { kind: 'tool_call', tool_call: { id: 'g1', name: 'Grep', title: 'Search: SetShells', status: 'completed' } }),
        ev(2, { kind: 'message', text: 'Found it.\nDetails follow.' }),
        ev(3, { kind: 'tool_call', tool_call: { id: 'r1', name: 'Read', title: 'Read publisher.go', status: 'running' } }),
      ],
      2,
    );
    expect(hidden).toBe(true);
    expect(steps.map((x) => `${x.mark} ${x.text}`)).toEqual(['¶ Found it.', '› Read publisher.go']);
  });
});

describe('BackgroundJobsComponent', () => {
  afterEach(() => vi.restoreAllMocks());

  function mount(a: SessionActivity | null, api: Partial<ApiClientService> = {}) {
    TestBed.configureTestingModule({ imports: [BackgroundJobsComponent], providers: [{ provide: ApiClientService, useValue: api }] });
    const fixture = TestBed.createComponent(BackgroundJobsComponent);
    fixture.componentRef.setInput('activity', a);
    fixture.componentRef.setInput('sessionId', 'c1');
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement };
  }

  it('renders nothing while nothing runs', () => {
    const { el } = mount(activity());
    expect(el.querySelector('[data-testid="background-jobs"]')).toBeNull();
  });

  it('shows collapsed rows that expand to the details, and +N more beyond three', () => {
    const { fixture, el } = mount(
      activity({
        nodes: [shell(1, { state: 'running', command: 'go test ./...', summary: 'running tests' }), shell(2), shell(3), agent('t1', { title: 'Survey code', label: 'Grep handleTaskEvent' })],
      }),
    );
    const rows = () => [...el.querySelectorAll<HTMLElement>('[data-testid="background-job"]')];
    expect(rows()).toHaveLength(3);
    expect(el.querySelector('[data-testid="background-jobs"]')?.getAttribute('aria-label')).toBe('Running in the background: 1 agent · 3 shells, 1 running');
    const more = el.querySelector<HTMLButtonElement>('[data-testid="background-jobs-more"]')!;
    expect(more.textContent?.trim()).toBe('+1 more');
    more.click();
    fixture.detectChanges();
    expect(rows()).toHaveLength(4);

    const busy = rows().find((r) => r.textContent?.includes('running tests'))!;
    const head = busy.querySelector<HTMLButtonElement>('button')!;
    expect(head.getAttribute('aria-expanded')).toBe('false');
    head.click();
    fixture.detectChanges();
    expect(head.getAttribute('aria-expanded')).toBe('true');
    const detail = busy.querySelector('[data-testid="background-job-detail"]')!;
    expect(detail.textContent).toContain('go test ./...');
    expect(detail.textContent).toContain('pid 1');
  });

  it('kills a shell after confirming, by pid and start time', async () => {
    const shellAction = vi.fn().mockResolvedValue({ ok: true, shells: 1 });
    const { fixture, el } = mount(activity({ nodes: [shell(7, { state: 'running' })] }), { shellAction } as Partial<ApiClientService>);
    const confirmSpy = vi.spyOn(TestBed.inject(ConfirmDialogService), 'confirm').mockResolvedValue(true);
    el.querySelector<HTMLButtonElement>('[data-testid="background-job"] button')!.click();
    fixture.detectChanges();
    el.querySelector<HTMLButtonElement>('[data-testid="background-job-kill"]')!.click();
    await fixture.whenStable();
    expect(confirmSpy).toHaveBeenCalledOnce();
    expect(shellAction).toHaveBeenCalledWith('chat', 'c1', 'kill', [{ pid: 7, started_at: iso(NOW - 7000) }]);
  });

  it('reads an expanded job’s output on its machine in a session started outside Syre', async () => {
    const nodeDetail = vi.fn().mockResolvedValue({ node_id: 'tb', available: true, output: 'ok pkg/a\nFAIL pkg/b\n' });
    TestBed.configureTestingModule({ imports: [BackgroundJobsComponent], providers: [{ provide: ApiClientService, useValue: { nodeDetail } }] });
    const fixture = TestBed.createComponent(BackgroundJobsComponent);
    fixture.componentRef.setInput('activity', activity({ chat_id: undefined, task_id: 't1', nodes: [job('tb', { command: 'go test ./...', has_output: true })] }));
    fixture.componentRef.setInput('sessionKind', 'task');
    fixture.componentRef.setInput('sessionId', 't1');
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    el.querySelector<HTMLButtonElement>('[data-testid="background-job"] button')!.click();
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(nodeDetail).toHaveBeenCalledWith('task', 't1', 'tb');
    expect(el.querySelector('[data-testid="background-job-output"]')?.textContent).toContain('FAIL pkg/b');
    fixture.destroy();
  });

  it('reads sub-agent detail for Syre-owned chats, shows the waiting banner, and emits openSubagent', async () => {
    const nodeDetail = vi.fn().mockResolvedValue({ node_id: 'ta', available: true, prompt: 'Run checks', agent_type: 'general-purpose', events: [] });
    TestBed.configureTestingModule({ imports: [BackgroundJobsComponent], providers: [{ provide: ApiClientService, useValue: { nodeDetail } }] });
    const fixture = TestBed.createComponent(BackgroundJobsComponent);
    fixture.componentRef.setInput('activity', activity({ nodes: [agent('ta', { title: 'F4a checks', label: 'Run: go test', has_output: true })] }));
    fixture.componentRef.setInput('sessionKind', 'chat');
    fixture.componentRef.setInput('sessionId', 'c1');
    fixture.componentRef.setInput('canInspectTranscript', true);
    const opened: Array<string | null> = [];
    fixture.componentInstance.openSubagent.subscribe((id) => opened.push(id));
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.querySelector('[data-testid="background-agents-waiting"]')?.textContent).toContain('Waiting for 1 background sub-agent to finish');
    el.querySelector<HTMLButtonElement>('[data-testid="background-job"] button')!.click();
    fixture.detectChanges();
    await fixture.whenStable();
    expect(nodeDetail).toHaveBeenCalledWith('chat', 'c1', 'ta');
    el.querySelector<HTMLButtonElement>('[data-testid="background-job-open-transcript"]')!.click();
    expect(opened).toEqual(['ta']);
    fixture.destroy();
  });

  it('marks a job that leaves the activity as finished instead of dropping it at once', () => {
    const { fixture, el } = mount(activity({ nodes: [agent('t1')] }));
    fixture.componentRef.setInput('activity', activity());
    fixture.detectChanges();
    const row = el.querySelector<HTMLElement>('[data-testid="background-job"]')!;
    expect(row.dataset['state']).toBe('ended');
    expect(row.querySelector('[data-testid="background-job-state"]')?.textContent?.trim()).toBe('finished');
  });
});
