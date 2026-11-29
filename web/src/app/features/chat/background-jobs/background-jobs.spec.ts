import { TestBed } from '@angular/core/testing';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { SessionActivity, ShellInfo, SubagentActivity } from '../../../core/models/activity.models';
import { ApiClientService } from '../../../core/services/api-client.service';
import { BackgroundJobsComponent } from './background-jobs.component';
import { JOB_LINGER_MS, elapsedText, jobRows, jobsSummary, mergeJobs, visibleJobs } from './background-jobs-logic';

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
    expect(b[0].word).toBe('writing');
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
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    const { fixture, el } = mount(activity({ shell_list: [shell(7, { busy: true })] }), { shellAction } as Partial<ApiClientService>);
    el.querySelector<HTMLButtonElement>('[data-testid="background-job"] button')!.click();
    fixture.detectChanges();
    el.querySelector<HTMLButtonElement>('[data-testid="background-job-kill"]')!.click();
    await fixture.whenStable();
    expect(shellAction).toHaveBeenCalledWith('chat', 'c1', 'kill', [{ pid: 7, started_at: iso(NOW - 7000) }]);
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
