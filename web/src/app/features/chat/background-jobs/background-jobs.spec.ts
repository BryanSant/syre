import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { SessionActivity, ShellInfo, SubagentActivity } from '../../../core/models/activity.models';
import { ApiClientService } from '../../../core/services/api-client.service';
import { ConfirmDialogService } from '../../../shared/confirm-dialog/confirm-dialog.service';
import { BackgroundJobsComponent } from './background-jobs.component';
import { BackgroundJob } from '../../../core/models/activity.models';
import { JOB_LINGER_MS, elapsedText, endedWord, jobRows, jobSteps, jobsSummary, mergeJobs, procOf, visibleJobs } from './background-jobs-logic';

const NOW = Date.parse('2026-11-29T16:00:00Z');
const iso = (ms: number) => new Date(ms).toISOString();

const shell = (pid: number, o: Partial<ShellInfo> = {}): ShellInfo => ({
  pid,
  command: `cmd ${pid}`,
  started_at: iso(NOW - pid * 1000),
  since: iso(NOW - 5000),
  ...o,
});
const agent = (id: string, o: Partial<SubagentActivity> = {}): SubagentActivity => ({ id, title: `Agent ${id}`, state: 'working', since: iso(NOW - 2000), ...o });
const activity = (o: Partial<SessionActivity> = {}): SessionActivity => ({ chat_id: 'c1', state: 'working', since: iso(NOW), at: iso(NOW), ...o });

describe('background jobs logic', () => {
  it('makes one row per shell (oldest first) and sub-agent, with readable titles and state words', () => {
    const rows = jobRows(
      activity({
        shell_list: [
          shell(3, { busy: true, summary: 'running tests', command: 'go test ./...' }),
          shell(9, { command: 'tail -f log' }),
          shell(1, { dangling: true }),
        ],
        subagents: [agent('t1', { state: 'thinking', label: 'Read file.go' })],
      }),
      NOW,
    );
    expect(rows.map((r) => [r.kind, r.title, r.line, r.word])).toEqual([
      ['shell', 'tail -f log', '', 'idle'],
      ['shell', 'running tests', 'go test ./...', 'running'],
      ['shell', 'cmd 1', '', 'left running'],
      ['agent', 'Agent t1', 'Read file.go', 'thinking'],
    ]);
    expect(rows[1].startedAt).toBe(NOW - 3000);
  });

  it('keeps first places, adds new jobs last, and lets a finished job linger before it leaves', () => {
    const a = jobRows(activity({ shell_list: [shell(1)], subagents: [agent('x')] }), NOW);
    const b = mergeJobs(a, jobRows(activity({ shell_list: [shell(2), shell(1)] }), NOW), NOW + 1000);
    expect(b.map((r) => `${r.key.split(':')[0]}:${r.state}`)).toEqual(['shell:idle', 'agent:ended', 'shell:idle']);
    expect(b[1].word).toBe('finished');
    expect(b[2].shell?.pid).toBe(2);
    const c = mergeJobs(b, jobRows(activity({ shell_list: [shell(2)] }), NOW), NOW + 2000);
    expect(c.find((r) => r.shell?.pid === 1)?.word).toBe('exited');
    expect(c.find((r) => r.kind === 'agent')).toBeTruthy();
    const d = mergeJobs(c, jobRows(activity({ shell_list: [shell(2)] }), NOW), NOW + 1000 + JOB_LINGER_MS);
    expect(d.map((r) => r.kind)).toEqual(['shell', 'shell']);
    const t = NOW + 2000 + 2 * JOB_LINGER_MS;
    const e = mergeJobs(d, [], t);
    expect(e.map((r) => r.state)).toEqual(['ended']);
    expect(mergeJobs(e, [], t + JOB_LINGER_MS)).toEqual([]);
  });

  it('keeps the start a sub-agent was first seen with when its state changes', () => {
    const a = jobRows(activity({ subagents: [agent('x', { since: iso(NOW - 60_000) })] }), NOW);
    const b = mergeJobs(a, jobRows(activity({ subagents: [agent('x', { state: 'speaking', since: iso(NOW) })] }), NOW), NOW);
    expect(b[0].startedAt).toBe(NOW - 60_000);
    expect(b[0].word).toBe('outputting');
  });

  it('shows three rows, live ones first, and counts the rest', () => {
    const rows = jobRows(activity({ shell_list: [shell(5), shell(4), shell(3), shell(2, { busy: true })] }), NOW);
    const v = visibleJobs(rows, false);
    expect(v.hidden).toBe(1);
    expect(v.shown.map((r) => r.shell?.pid)).toEqual([5, 4, 2]);
    expect(visibleJobs(rows, true).shown).toHaveLength(4);
  });

  it('summarises and times jobs in words', () => {
    const rows = jobRows(activity({ shell_list: [shell(1, { busy: true }), shell(2)], subagents: [agent('a')] }), NOW);
    expect(jobsSummary(rows)).toBe('2 shells, 1 running · 1 sub-agent');
    expect(jobsSummary([])).toBe('Nothing running');
    expect([8_000, 192_000, 2 * 3600_000 + 5 * 60_000, 3 * 86400_000].map(elapsedText)).toEqual(['8s', '3m 12s', '2h 5m', '3d']);
  });
});

const job = (id: string, o: Partial<BackgroundJob> = {}): BackgroundJob => ({
  id,
  kind: 'shell',
  state: 'running',
  started_at: iso(NOW - 60_000),
  since: iso(NOW - 60_000),
  ...o,
});

describe('background jobs from activity.jobs', () => {
  it('prefers the reported jobs, in their order, with readable titles and results', () => {
    const rows = jobRows(
      activity({
        shell_list: [shell(99)],
        jobs: [
          job('tb', { command: 'go test ./...', summary: 'running Go tests', pid: 41, proc_started_at: iso(NOW - 59_000) }),
          job('ta', { kind: 'agent', title: 'Survey code', state: 'working', label: 'Search: SetShells' }),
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
    const rows = jobRows(activity({ jobs: [job('tb', { state: 'done', exit_code: 0, ended_at: iso(NOW - 2000) })] }), NOW);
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
        shell_list: [shell(1, { busy: true, command: 'go test ./...', summary: 'running tests' }), shell(2), shell(3)],
        subagents: [agent('t1', { title: 'Survey code', label: 'Grep handleTaskEvent' })],
      }),
    );
    const rows = () => [...el.querySelectorAll<HTMLElement>('[data-testid="background-job"]')];
    expect(rows()).toHaveLength(3);
    expect(el.querySelector('[data-testid="background-jobs"]')?.getAttribute('aria-label')).toBe('Running in the background: 3 shells, 1 running · 1 sub-agent');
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
    const { fixture, el } = mount(activity({ shell_list: [shell(7, { busy: true })] }), { shellAction } as Partial<ApiClientService>);
    const confirmSpy = vi.spyOn(TestBed.inject(ConfirmDialogService), 'confirm').mockResolvedValue(true);
    el.querySelector<HTMLButtonElement>('[data-testid="background-job"] button')!.click();
    fixture.detectChanges();
    el.querySelector<HTMLButtonElement>('[data-testid="background-job-kill"]')!.click();
    await fixture.whenStable();
    expect(confirmSpy).toHaveBeenCalledOnce();
    expect(shellAction).toHaveBeenCalledWith('chat', 'c1', 'kill', [{ pid: 7, started_at: iso(NOW - 7000) }]);
  });

  it('reads an expanded job’s output on its machine in a session started outside Syre', async () => {
    const jobDetail = vi.fn().mockResolvedValue({ job_id: 'tb', available: true, output: 'ok pkg/a\nFAIL pkg/b\n' });
    TestBed.configureTestingModule({ imports: [BackgroundJobsComponent], providers: [{ provide: ApiClientService, useValue: { jobDetail } }] });
    const fixture = TestBed.createComponent(BackgroundJobsComponent);
    fixture.componentRef.setInput('activity', activity({ chat_id: undefined, task_id: 't1', jobs: [job('tb', { command: 'go test ./...', has_output: true })] }));
    fixture.componentRef.setInput('sessionKind', 'task');
    fixture.componentRef.setInput('sessionId', 't1');
    fixture.detectChanges();
    const el = fixture.nativeElement as HTMLElement;
    el.querySelector<HTMLButtonElement>('[data-testid="background-job"] button')!.click();
    fixture.detectChanges();
    await fixture.whenStable();
    fixture.detectChanges();
    expect(jobDetail).toHaveBeenCalledWith('t1', 'tb');
    expect(el.querySelector('[data-testid="background-job-output"]')?.textContent).toContain('FAIL pkg/b');
    fixture.destroy();
  });

  it('marks a job that leaves the activity as finished instead of dropping it at once', () => {
    const { fixture, el } = mount(activity({ subagents: [agent('t1')] }));
    fixture.componentRef.setInput('activity', activity());
    fixture.detectChanges();
    const row = el.querySelector<HTMLElement>('[data-testid="background-job"]')!;
    expect(row.dataset['state']).toBe('ended');
    expect(row.querySelector('[data-testid="background-job-state"]')?.textContent?.trim()).toBe('finished');
  });
});
