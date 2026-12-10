import { describe, expect, it } from 'vitest';
import { Project, Task, Issue, IssueEdge } from '../../core/models/syre.models';
import { WorkItem } from '../../core/state/work-logic';
import { BoardInputs, buildIssueBoard, columnForStatus, defaultLaneBy, descendantWorkIssues, digestLineFromJSON, isRollupBlocked, rollupOf, unfinishedBlockers } from './board-logic';
import { deriveSlugPreview } from '../../core/models/issue-label';

const project = (id: string, name: string): Project => ({ id, sid: `p${id}`, name, is_default: false, created_at: '', autopilot: false, autopilot_paused: false });

function issue(partial: Partial<Issue> & Pick<Issue, 'id' | 'title'>): Issue {
  return {
    orphan_policy: '',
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
    version: 1,
    ...partial,
  };
}

function edge(issueId: string, blockedById: string): IssueEdge {
  return { issue_id: issueId, blocked_by_id: blockedById, created_at: '' };
}

function adHoc(partial: Partial<WorkItem> & Pick<WorkItem, 'id' | 'title'>): WorkItem {
  return {
    sid: partial.sid ?? partial.id,
    kind: 'task',
    sessionKind: 'agent',
    agent: 'mock',
    workerId: '',
    machine: 'desk',
    projectKey: 'p:proj',
    projectName: 'Billing',
    status: 'running',
    column: 'running',
    control: 'AUTO',
    live: true,
    occupiesSlot: true,
    stale: false,
    observed: false,
    origin: 'orchestrator',
    goal: '',
    now: 'Working',
    questions: 0,
    hasChanges: false,
    createdAt: '',
    updatedAt: '',
    ...partial,
  };
}

function board(over: Partial<BoardInputs> = {}) {
  return buildIssueBoard({
    issues: [],
    edges: [],
    digests: {},
    projects: [project('proj', 'Billing')],
    workers: {},
    tasks: [],
    adHoc: [],
    expedited: () => false,
    laneBy: 'epic',
    showBacklog: false,
    showClosed: false,
    ...over,
  });
}

describe('column mapping', () => {
  it('maps status categories onto board columns', () => {
    expect(columnForStatus('backlog')).toBe('backlog');
    expect(columnForStatus('ready')).toBe('queued');
    expect(columnForStatus('running')).toBe('running');
    expect(columnForStatus('awaiting_decision')).toBe('awaiting_decision');
    expect(columnForStatus('review')).toBe('review');
    expect(columnForStatus('done')).toBe('done');
    expect(columnForStatus('failed')).toBe('done');
    expect(columnForStatus('canceled')).toBe('done');
  });

  it('hides backlog and failed/canceled until their toggles are on', () => {
    const issues = [
      issue({ id: 'b', title: 'Later', status: 'backlog' }),
      issue({ id: 'f', title: 'Broke', status: 'failed' }),
      issue({ id: 'c', title: 'Stopped', status: 'canceled' }),
      issue({ id: 'd', title: 'Shipped', status: 'done' }),
    ];
    const hidden = board({ issues, laneBy: 'project' });
    expect(hidden.columns).toEqual(['queued', 'running', 'awaiting_decision', 'review', 'done']);
    const done = hidden.lanes.find((l) => l.key === 'p:proj')!.cells.done.map((c) => c.id);
    expect(done).toEqual(['d']);
    const shown = board({ issues, laneBy: 'project', showBacklog: true, showClosed: true });
    expect(shown.columns[0]).toBe('backlog');
    expect(shown.lanes.find((l) => l.key === 'p:proj')!.cells.backlog.map((c) => c.id)).toEqual(['b']);
    expect(shown.lanes.find((l) => l.key === 'p:proj')!.cells.done.map((c) => c.id).sort()).toEqual(['c', 'd', 'f']);
  });

  it('leaves containers off the board and keeps ad-hoc work that has no issue', () => {
    const issues = [
      issue({ id: 'epic', title: 'Checkout', kind: 'epic', status: 'ready' }),
      issue({ id: 'a', title: 'Pay', parent_id: 'epic', status: 'running' }),
    ];
    const linked = adHoc({ id: 'task-a', title: 'Linked', task: { id: 'task-a', issue_id: 'a' } as Task });
    const free = adHoc({ id: 'task-b', sid: 'tfree', title: 'Scratch' });
    const b = board({ issues, adHoc: [linked, free], laneBy: 'project' });
    const ids = b.lanes.flatMap((l) => Object.values(l.cells).flat().map((c) => c.id));
    expect(ids).toContain('a');
    expect(ids).toContain('task-b');
    expect(ids).not.toContain('epic');
    expect(ids).not.toContain('task-a');
    expect(b.lanes.find((l) => l.name === 'Ad-hoc')).toBeUndefined();
  });
});

describe('blocked detection', () => {
  const a = issue({ id: 'a', sid: 'ia', title: 'A', status: 'ready' });
  const b = issue({ id: 'b', sid: 'ib', title: 'B', status: 'ready' });
  const byId = { a, b };

  it('treats a ready issue as blocked until every blocker is done', () => {
    const edges = [edge('b', 'a')];
    expect(unfinishedBlockers('b', edges, byId).map((x) => x.sid)).toEqual(['ia']);
    expect(isRollupBlocked(b, edges, byId)).toBe(true);
    const queued = board({ issues: [a, b], edges, laneBy: 'project' }).lanes.find((l) => l.key === 'p:proj')!.cells.queued;
    const card = queued.find((c) => c.id === 'b')!;
    expect(card.blocked).toBe(true);
    expect(card.blockers.map((x) => x.sid)).toEqual(['ia']);
    expect(queued.find((c) => c.id === 'a')!.blocked).toBe(false);
  });

  it('clears the block when the blocker is done', () => {
    const doneA = { ...a, status: 'done' as const };
    const edges = [edge('b', 'a')];
    expect(unfinishedBlockers('b', edges, { a: doneA, b })).toEqual([]);
    const queued = board({ issues: [doneA, b], edges, laneBy: 'project' }).lanes.find((l) => l.key === 'p:proj')!.cells.queued;
    expect(queued.find((c) => c.id === 'b')!.blocked).toBe(false);
  });

  it('counts awaiting_decision and open blockers in a rollup, not closed issues', () => {
    const ask = issue({ id: 'n', title: 'Ask', status: 'awaiting_decision' });
    const failed = issue({ id: 'f', title: 'Fail', status: 'failed' });
    const edges = [edge('b', 'a'), edge('f', 'a')];
    const items = [a, b, ask, failed];
    const by = Object.fromEntries(items.map((t) => [t.id, t]));
    expect(rollupOf(items, edges, by)).toMatchObject({ total: 4, done: 0, running: 0, blocked: 2 });
  });
});

describe('swimlanes and rollups', () => {
  const initiative = issue({ id: 'init', title: 'Pay down debt', kind: 'initiative' });
  const epic = issue({ id: 'epic', title: 'Checkout', kind: 'epic', parent_id: 'init' });
  const other = issue({ id: 'epic2', title: 'Billing', kind: 'epic', parent_id: 'init' });
  const a = issue({ id: 'a', title: 'A', parent_id: 'epic', status: 'done', acceptance: [{ text: 'ships', done: true }] });
  const b = issue({ id: 'b', title: 'B', parent_id: 'epic', status: 'running', priority: 'P0', attempt: 2 });
  const c = issue({ id: 'c', title: 'C', parent_id: 'epic2', status: 'ready' });
  const loose = issue({ id: 'z', title: 'Loose', status: 'ready' });
  const issues = [initiative, epic, other, a, b, c, loose];
  const edges = [edge('c', 'a')];

  it('defaults to epic when any epic exists', () => {
    expect(defaultLaneBy(issues)).toBe('epic');
    expect(defaultLaneBy([loose])).toBe('project');
  });

  it('groups by epic, with P0 in Expedite and a descendant rollup on the lane', () => {
    const b = board({ issues, edges, laneBy: 'epic' });
    expect(b.lanes[0].name).toBe('Expedite');
    expect(b.lanes[0].cells.running.map((c) => c.id)).toEqual(['b']);
    expect(b.lanes[0].cells.running[0].attempt).toBe(2);
    const checkout = b.lanes.find((l) => l.name === 'Checkout')!;
    expect(checkout.cells.done.map((c) => c.id)).toEqual(['a']);
    expect(checkout.rollup).toMatchObject({ total: 2, done: 1, running: 1, blocked: 0 });
    expect(b.lanes.find((l) => l.name === 'Billing')!.cells.queued.map((c) => c.id)).toEqual(['c']);
    expect(b.lanes.find((l) => l.name === 'No epic')!.cells.queued.map((c) => c.id)).toEqual(['z']);
    expect(descendantWorkIssues('init', issues).map((t) => t.id).sort()).toEqual(['a', 'b', 'c']);
  });

  it('groups by initiative and by project', () => {
    const byInit = board({ issues, edges, laneBy: 'initiative' });
    const lane = byInit.lanes.find((l) => l.name === 'Pay down debt')!;
    expect(lane.cells.done.map((c) => c.id)).toEqual(['a']);
    expect(lane.cells.queued.map((c) => c.id)).toEqual(['c']);
    expect(lane.rollup).toMatchObject({ total: 3, done: 1, running: 1, blocked: 0 });
    const byProject = board({ issues, edges, laneBy: 'project' });
    const proj = byProject.lanes.find((l) => l.name === 'Billing')!;
    expect(proj.rollup).toMatchObject({ total: 4, done: 1, running: 1 });
    expect(Object.values(proj.cells).flat().map((c) => c.id).sort()).toEqual(['a', 'c', 'z']);
  });

  it('puts an expedited ad-hoc card in Expedite and shows lease, digest and acceptance on an issue', () => {
    const running = issue({
      id: 'r',
      title: 'Run',
      status: 'running',
      attempt: 3,
      acceptance: [
        { text: 'one', done: true },
        { text: 'two', done: false },
      ],
      lease: { worker_id: 'w1', task_id: 'task-1', expires_at: '' },
    });
    const task = { id: 'task-1', issue_id: 'r', agent: 'claude', digest_json: '' } as Task;
    const b = board({
      issues: [running],
      laneBy: 'project',
      workers: { w1: { name: 'desk' } },
      tasks: [task],
      digests: { r: { issue_id: 'r', summary: 'halfway through the migration', agent: 'claude', machine: 'desk' } },
      adHoc: [adHoc({ id: 'free', title: 'Scratch', column: 'running' })],
      expedited: (id) => id === 'free',
    });
    expect(b.lanes[0].cells.running.map((c) => c.title)).toEqual(['Scratch']);
    const card = b.lanes.find((l) => l.key === 'p:proj')!.cells.running[0];
    expect(card.leaseMachine).toBe('desk');
    expect(card.leaseAgent).toBe('claude');
    expect(card.digest).toBe('halfway through the migration');
    expect(card.acceptanceDone).toBe(1);
    expect(card.acceptanceTotal).toBe(2);
    expect(card.attempt).toBe(3);
  });
});

describe('digest lines', () => {
  it('reads the summary out of digest JSON', () => {
    expect(digestLineFromJSON('t', '{"summary":"landed it","agent":"claude","machine":"desk"}')).toMatchObject({
      summary: 'landed it',
      agent: 'claude',
      machine: 'desk',
    });
    expect(digestLineFromJSON('t', 'not json')).toBeNull();
  });
});

describe('waiting for you', () => {
  const session = (id: string, partial: Partial<Task>): Task =>
    ({ id, sid: id, worker_id: 'w1', agent: 'claude', workdir: '', effective_dir: '', branch: '', mode: 'chat', origin: 'direct', permission_mode: 'full_access', orphan_policy: 'fail', prompt: '', status: 'idle', summary: '', created_at: '', issue_id: 'r', ...partial }) as Task;
  const cardOf = (tasks: Task[], activity?: BoardInputs['taskActivity']) =>
    board({ issues: [issue({ id: 'r', title: 'Worked by hand', status: 'running' })], laneBy: 'project', tasks, taskActivity: activity }).lanes.find((l) => l.key === 'p:proj')!.cells.running[0];

  it('marks a running issue whose open sessions all wait for the user: a chat between turns, a terminal at its prompt', () => {
    expect(cardOf([session('chat', {})]).waiting).toBe(true);
    expect(cardOf([session('agent-term', { mode: 'interactive', session_kind: 'terminal', status: 'waiting_input' })]).waiting).toBe(true);
    const shell = session('shell', { agent: 'shell', mode: 'interactive', session_kind: 'terminal', status: 'running' });
    expect(cardOf([shell]).waiting).toBe(true);
    expect(cardOf([shell], () => ({ state: 'working' }) as never).waiting).toBe(false);
    // Ended sessions are not open.
    expect(cardOf([session('chat', { status: 'completed' }), session('chat2', { status: 'idle' })]).waiting).toBe(true);
  });

  it('does not mark one whose session works, or that no session of the user holds', () => {
    expect(cardOf([session('chat', { status: 'running' })]).waiting).toBe(false);
    expect(cardOf([session('chat', {}), session('chat2', { status: 'running' })]).waiting).toBe(false);
    expect(cardOf([]).waiting).toBe(false);
    expect(cardOf([session('chat', { status: 'completed' })]).waiting).toBe(false);
    expect(cardOf([session('run', { origin: 'orchestrator', status: 'waiting_input' })]).waiting).toBe(false);
  });
});

describe('stall line on the card', () => {
  const now = Date.parse('2026-12-05T14:00:00Z');
  const quiet = { chat_id: 'c', task_id: 't1', issue_id: 'r', state: 'quiet', shape: 'mid_turn', subject: '`npm test`', command_state: 'inert', quiet_since: new Date(now - 12 * 60_000).toISOString(), at: new Date(now).toISOString(), facts: 'npm test (started 13:48) has shown nothing' } as const;
  const cardIn = (status: Issue['status'], column: 'running' | 'queued' | 'review', s?: object) =>
    board({ issues: [issue({ id: 'r', title: 'Hung', status, lease: { worker_id: 'w', task_id: 't1' } as never })], laneBy: 'project', issueStall: () => s as never, now }).lanes.find((l) => l.key === 'p:proj')!.cells[column][0];

  it('shows the stall line of the issue’s session, with the facts as its title', () => {
    const card = cardIn('running', 'running', quiet);
    expect(card.stall).toBe('Quiet 12m: `npm test` shows no CPU or output');
    expect(card.stallTitle).toBe(quiet.facts);
    expect(cardIn('ready', 'queued', { ...quiet, state: 'stalled' }).stall).toBe('Stalled: attempt ended');
  });

  it('shows nothing for a session that is fine or an issue in review', () => {
    expect(cardIn('running', 'running', { ...quiet, state: 'active' }).stall).toBeUndefined();
    expect(cardIn('running', 'running').stall).toBeUndefined();
    expect(cardIn('review', 'review', quiet).stall).toBeUndefined();
  });
});
