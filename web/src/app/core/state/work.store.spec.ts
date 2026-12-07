import { TestBed } from '@angular/core/testing';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { SessionActivity } from '../models/activity.models';
import { ChatSession, DEFAULT_PROJECT_ID, Project, Repo, Task, Worker } from '../models/syre.models';
import { ApiClientService } from '../services/api-client.service';
import { activityFromTaskStatus, bucketOf, chatTitle, groupWork, loadLevelOf, newSessionLabel, normalizeRemoteUrl, nowTitle, projectForPath, taskNow, taskTitle } from './activity-logic';
import { ActivityStore } from './activity.store';
import { FleetStore } from './fleet.store';
import { OrchestratorStore } from './orchestrator.store';
import { WorkStore } from './work.store';
import { buildWorkItems, countWorkerSlots, isManagedChatItem } from './work-logic';

const proj = (id: string, name: string, extra: Partial<Project> = {}): Project =>
  ({ id, sid: 'p' + id, name, is_default: false, created_at: '', ...extra }) as Project;
const defProj = { id: 'def', sid: 'pdef', name: 'Default Project', is_default: true, created_at: '' } as Project;
const repo = (projectId: string, name: string): Repo =>
  ({ id: 'r-' + name, sid: 'r', project_ids: [projectId], name, remote_url: `https://github.com/org/${name}.git`, created_at: '' }) as Repo;

function task(id: string, status: Task['status'], extra: Partial<Task> = {}): Task {
  return {
    id,
    sid: 't' + id,
    worker_id: 'w1',
    agent: 'claude',
    status,
    prompt: `Prompt of ${id}\nmore`,
    project_id: 'def',
    workdir: '/elsewhere',
    effective_dir: '',
    created_at: '2026-11-23T10:00:00Z',
    ...extra,
  } as Task;
}

function chat(id: string, status: string, extra: Partial<ChatSession> = {}): ChatSession {
  return { id, sid: 'c' + id, title: `Chat ${id}`, provider: '', model: '', created_at: '', updated_at: '', backend: 'agent', worker_id: 'w1', agent: 'claude', status, ...extra } as ChatSession;
}

function act(key: { task_id?: string; chat_id?: string }, state: SessionActivity['state'], extra: Partial<SessionActivity> = {}): SessionActivity {
  return { ...key, state, since: '2026-11-23T10:00:00Z', at: '2026-11-23T10:00:01Z', ...extra };
}

describe('activity logic', () => {
  it('buckets by activity, with a terminal task status winning', () => {
    expect(bucketOf(act({ task_id: 't' }, 'working'))).toBe('running');
    expect(bucketOf(act({ task_id: 't' }, 'speaking'))).toBe('running');
    expect(bucketOf(act({ task_id: 't' }, 'asking'))).toBe('awaiting_decision');
    expect(bucketOf(act({ task_id: 't' }, 'blocked'))).toBe('blocked');
    expect(bucketOf(act({ task_id: 't' }, 'queued'))).toBe('queued');
    expect(bucketOf(act({ task_id: 't' }, 'error'))).toBe('done');
    expect(bucketOf(act({ task_id: 't' }, 'working'), 'completed')).toBe('done');
  });

  it('derives a coarse activity from a task status', () => {
    expect(activityFromTaskStatus(task('a', 'queued')).state).toBe('queued');
    expect(activityFromTaskStatus(task('a', 'waiting_input')).state).toBe('asking');
    const paused = activityFromTaskStatus(task('a', 'suspended', { suspended_by: 'pause' }));
    expect(paused.state).toBe('blocked');
    expect(paused.label).toContain('Pause');
    const failed = activityFromTaskStatus(task('a', 'failed', { summary: 'boom\nstack' }));
    expect(failed).toMatchObject({ state: 'error', label: 'boom', coarse: true });
  });

  it('calls a chat "New session" until a prompt, agent, issue or user names it', () => {
    expect(chatTitle({ title: 'New session', title_source: 'default' })).toEqual({ text: 'New session', untitled: true });
    // The stored placeholder does not matter: a default title is untitled.
    expect(chatTitle({ title: 'Orchestrator', title_source: 'default' })).toEqual({ text: 'New session', untitled: true });
    expect(chatTitle({ title: 'Fix the reconnect loop', title_source: 'prompt' })).toEqual({ text: 'Fix the reconnect loop', untitled: false });
    expect(chatTitle({ title: 'Questions', title_source: 'default', issue_id: 'SYR-2Q0CH' })).toEqual({ text: 'Questions', untitled: false });
    expect(chatTitle({ title: '   ', title_source: 'user' })).toEqual({ text: 'New session', untitled: true });
    expect([1, 2, 3].map(newSessionLabel)).toEqual(['New session', 'New session 2', 'New session 3']);
  });

  it('never leaves a title or now line blank', () => {
    const bare = task('a', 'running', { prompt: '' });
    expect(taskTitle(bare)).toMatchObject({ text: 'New session', untitled: true });
    expect(taskTitle(task('a', 'running', { issue_id: 'SYR-2Q0CH', issue_title: 'Questions' })).text).toBe('SYR-2Q0CH Questions');
    expect(taskTitle(task('a', 'running', { title: 'Mobile card' })).source).toBe('title');
    // Orchestrator narration > live tool label > title.
    const t = task('a', 'running', { title: 'Mobile card' });
    expect(taskNow(t, act({ task_id: 'a' }, 'thinking'))).toEqual({ text: 'Mobile card', source: 'title' });
    expect(taskNow(t, act({ task_id: 'a' }, 'working', { tool: 'Bash', label: 'Run: go test ./...' }))).toEqual({
      text: 'Run: go test ./...',
      source: 'activity',
    });
    expect(taskNow({ ...t, narration: 'Porting the card' }, act({ task_id: 'a' }, 'working', { label: 'x' })).source).toBe('orchestrator');
  });

  it("shows the hub's summary of the running tool and keeps the raw label as the hover title", () => {
    const raw = 'Bash: cd /private/var/tmp/syre-live/x && python -m pytest -q';
    const a = act({ task_id: 'a' }, 'working', { tool: 'Bash', label: raw, summary: 'running tests' });
    const t = task('a', 'running', { title: 'Word count' });
    expect(taskNow(t, a)).toEqual({ text: 'running tests', source: 'activity' });
    expect(nowTitle(a)).toBe(raw);
    expect(nowTitle(act({ task_id: 'a' }, 'thinking', { label: 'old' }))).toBeUndefined();
    const [g] = groupWork({ projects: [defProj], repos: [], tasks: [t], chats: [], activityOf: () => a });
    expect(g.items[0].now).toBe('running tests');
    expect(g.items[0].nowTitle).toBe(raw);
  });

  it('maps load scores to levels at the documented thresholds', () => {
    expect(loadLevelOf(0.39)).toBe('light');
    expect(loadLevelOf(0.4)).toBe('medium');
    expect(loadLevelOf(0.75)).toBe('medium');
    expect(loadLevelOf(0.76)).toBe('heavy');
  });

  it('normalizes git remote URLs and resolves projectForPath via reported checkouts', () => {
    expect(normalizeRemoteUrl('git@GitHub.COM:Org/Syre.git')).toBe('github.com/Org/Syre');
    expect(normalizeRemoteUrl('https://github.com/Org/Syre.git/')).toBe('github.com/Org/Syre');
    expect(normalizeRemoteUrl('ssh://git@github.com:22/Org/Syre')).toBe('github.com/Org/Syre');

    const repos = [repo('p1', 'syre'), repo('p2', 'site')];
    const workers: Record<string, Worker> = {
      w1: {
        id: 'w1',
        sid: 'm1',
        name: 'mac',
        host_group: 'dev',
        os: 'darwin',
        arch: 'arm64',
        isolation: 'host',
        permission_mode: 'full_access',
        agents: ['claude'],
        tags: {},
        status: 'online',
        last_seen_at: '',
        facts: {
          cpu_cores: 8,
          ram_total_mb: 16384,
          swap_total_mb: 0,
          swap_used_mb: 0,
          disk_total_gb: 500,
          disk_free_gb: 200,
          tmp_is_tmpfs: false,
          is_wsl: false,
          is_container: false,
          is_mac_container: false,
          is_vm: false,
          checkouts: [
            { path: '/Users/dev/src/syre', remote_url: 'git@GITHUB.COM:org/syre.git', branch: 'main' },
            { path: '/Users/dev/src/site', remote_url: 'https://github.com/org/site', branch: 'main' },
          ],
        },
      },
    };
    expect(projectForPath(repos, 'w1', '/Users/dev/src/syre', workers)).toBe('p1');
    expect(projectForPath(repos, 'w1', '/Users/dev/src/syre/internal/controller', workers)).toBe('p1');
    expect(projectForPath(repos, 'w1', '/Users/dev/src/syre2', workers)).toBeNull();
    expect(projectForPath(repos, 'w1', '/Users/dev/src/site/web', workers)).toBe('p2');
    expect(projectForPath(repos, 'w2', '/Users/dev/src/syre', workers)).toBeNull();
  });

  it('groups by project, puts Syre-originated work under Default and observed sessions under External Agents', () => {
    const groups = groupWork({
      projects: [defProj, proj('p1', 'Syre', { headline: 'Ship mobile questions' }), proj('p2', 'Website')],
      repos: [repo('p1', 'syre'), repo('p2', 'site')],
      tasks: [
        task('t1', 'running', { project_id: 'p1', title: 'Card' }),
        task('t2', 'waiting_input', { project_id: 'p1' }),
        task('t3', 'queued', { project_id: 'p2' }),
        task('obs', 'running', { origin: 'external', project_id: 'p2', effective_dir: '/src/site/web' }),
        task('obs-loose', 'running', { origin: 'external', effective_dir: '/tmp/cli' }),
        task('loose', 'completed'),
        task('scratch', 'running', { origin: 'scratch' }),
        task('sh', 'running', { agent: 'shell' }),
      ],
      chats: [chat('c2', 'done', { cwd: '/tmp' }), chat('orch', 'working', { fleet_tools: true })],
      activityOf: (k) => (k === 'task:t1' ? act({ task_id: 't1' }, 'working', { label: 'Run: go test' }) : undefined),
    });
    expect(groups.map((g) => g.name)).toEqual(['Syre', 'Default Project', 'Website', 'External Agents']);
    const [syre, defGroup, website, other] = groups;
    expect(syre.headline).toBe('Ship mobile questions');
    expect(syre.headlineSource).toBe('orchestrator');
    expect(syre.counts).toMatchObject({ running: 1, awaiting_decision: 1, queued: 0, done: 0 });
    // Awaiting decision first.
    expect(syre.items[0].id).toBe('t2');
    expect(syre.items.find((i) => i.id === 't1')?.now).toBe('Run: go test');
    expect(website.counts).toMatchObject({ running: 1, queued: 1 });
    expect(website.items.find((i) => i.id === 'obs')?.observed).toBe(true);
    // Fallback headline from facts.
    expect(website.headline).toMatch(/^Working on /);
    // Syre-originated unassigned work (including Orchestrator chats) belongs under Default.
    expect(defGroup.items.map((i) => i.id).sort()).toEqual(['c2', 'loose', 'orch']);
    // Non-Syre observed sessions without a project go under External Agents.
    expect(other.items.map((i) => i.id)).toEqual(['obs-loose']);
    for (const g of groups) {
      expect(g.headline.trim()).not.toBe('');
      for (const it of g.items) {
        expect(it.title.trim()).not.toBe('');
        expect(it.now.trim()).not.toBe('');
      }
    }
  });

  it('uses explicit chat project_id before checkout path matching, and falls back to Ad-hoc', () => {
    const workers: Record<string, Worker> = {
      w1: {
        id: 'w1',
        name: 'desk',
        host_group: 'desk',
        status: 'online',
        facts: {
          cpu_cores: 8,
          ram_total_mb: 16384,
          swap_total_mb: 0,
          swap_used_mb: 0,
          disk_total_gb: 500,
          disk_free_gb: 200,
          tmp_is_tmpfs: false,
          is_wsl: false,
          is_container: false,
          is_mac_container: false,
          is_vm: false,
          checkouts: [{ path: '/src/syre', remote_url: 'https://github.com/org/syre.git', branch: 'main' }],
        },
      } as Worker,
    };
    const groups = groupWork({
      projects: [proj('p1', 'Syre'), proj('p2', 'Website')],
      repos: [repo('p1', 'syre')],
      workers,
      tasks: [task('obs', 'running', { origin: 'external', project_id: '', workdir: '/tmp/scratch' })],
      chats: [
        chat('c-explicit', 'working', { project_id: 'p2', cwd: '/src/syre' }),
        chat('c-path', 'working', { cwd: '/src/syre/web' }),
        chat('c-loose', 'working', { cwd: '/Users/bryan' }),
      ],
      activityOf: () => undefined,
    });
    const byName = Object.fromEntries(groups.map((g) => [g.name, g.items.map((i) => i.id)]));
    expect(byName['Website']).toEqual(['c-explicit']);
    expect(byName['Syre']).toEqual(['c-path']);
    expect(byName['Ad-hoc']).toEqual(['c-loose']);
    expect(byName['External Agents']).toEqual(['obs']);
  });
});

describe('WorkStore + ActivityStore', () => {
  let fleet: FleetStore;
  let activity: ActivityStore;
  let orch: OrchestratorStore;
  let work: WorkStore;

  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [{ provide: ApiClientService, useValue: { getFleet: vi.fn() } }],
    });
    fleet = TestBed.inject(FleetStore);
    activity = TestBed.inject(ActivityStore);
    orch = TestBed.inject(OrchestratorStore);
    work = TestBed.inject(WorkStore);
    fleet.projects.set([defProj, proj('p1', 'Syre')]);
    fleet.repos.set([repo('p1', '/src/syre')]);
  });

  afterEach(() => TestBed.resetTestingModule());

  it('keeps counts correct as tasks move and activity arrives', () => {
    fleet.upsertTask(task('t1', 'queued', { project_id: 'p1' }));
    fleet.upsertTask(task('t2', 'queued', { project_id: 'p1' }));
    const counts = () => work.projectGroups().find((g) => g.projectId === 'p1')!.counts;
    expect(counts()).toMatchObject({ queued: 2, running: 0, awaiting_decision: 0, done: 0 });

    fleet.upsertTask(task('t1', 'running', { project_id: 'p1' }));
    expect(counts()).toMatchObject({ queued: 1, running: 1 });

    activity.apply(act({ task_id: 't1' }, 'asking', { label: 'Allow rm -rf build/?' }));
    expect(counts()).toMatchObject({ queued: 1, running: 0, awaiting_decision: 1 });
    expect(work.itemsByKey()['task:t1'].now).toBe('Allow rm -rf build/?');

    // An older report never reverts a newer one.
    activity.apply(act({ task_id: 't1' }, 'working', { at: '2026-11-23T09:00:00Z' }));
    expect(activity.forTask('t1')?.state).toBe('asking');

    fleet.upsertTask(task('t1', 'completed', { project_id: 'p1' }));
    fleet.upsertTask(task('t2', 'failed', { project_id: 'p1' }));
    expect(counts()).toMatchObject({ queued: 0, running: 0, awaiting_decision: 0, done: 2, failed: 1 });
    expect(work.totals().done).toBe(2);
  });

  it('exposes activity per chat and per task, with status fallbacks', () => {
    orch.sessions.set([chat('c1', 'awaiting_decision', { cwd: '/src/syre' })]);
    fleet.upsertTask(task('t1', 'running', { project_id: 'p1' }));
    expect(work.chatActivity('c1')?.state).toBe('asking');
    expect(work.taskActivity('t1')?.state).toBe('thinking');
    activity.applySnapshot([act({ chat_id: 'c1' }, 'speaking', { tokens_per_sec: 42 }), act({ task_id: 't1' }, 'working', { tool: 'Edit' })]);
    expect(activity.byChat()['c1'].tokens_per_sec).toBe(42);
    expect(activity.byTask()['t1'].tool).toBe('Edit');
    expect(work.projectGroups().find((g) => g.projectId === 'p1')!.counts.running).toBe(1);
    expect(work.totals().running).toBe(2);
    activity.forget('chat:c1');
    expect(activity.forChat('c1')).toBeUndefined();
  });

  it('exposes load per online worker in the fleet store', () => {
    const load = { score: 0.8, raw: 0.9, level: 'heavy' as const, cause: 'cpu' as const, updated_at: '' };
    fleet.upsertWorker({ id: 'w1', name: 'w1', host_group: 'w1', status: 'online', load } as Worker);
    expect(fleet.loadByWorker()['w1']).toEqual(load);
    // An update without load (facts, wake lock) keeps it.
    fleet.upsertWorker({ id: 'w1', name: 'w1', host_group: 'w1', status: 'online' } as Worker);
    expect(fleet.loadByWorker()['w1']?.level).toBe('heavy');
    fleet.upsertWorker({ id: 'w1', name: 'w1', host_group: 'w1', status: 'offline' } as Worker);
    expect(fleet.loadByWorker()['w1']).toBeUndefined();
  });

  it('disambiguates shared repos: 1 non-default project matches, >1 non-default defaults to Ad-hoc unless explicit', () => {
    const p1 = proj('p1', 'Alpha');
    const p2 = proj('p2', 'Beta');
    const def = proj(DEFAULT_PROJECT_ID, 'Ad-hoc', { is_default: true });
    const projects = [def, p1, p2];
    const repos: Repo[] = [
      {
        id: 'r-solo',
        sid: 'rsolo',
        project_ids: ['p1', DEFAULT_PROJECT_ID],
        name: 'solo',
        identity: 'remote', remote_url: 'https://github.com/acme/solo.git',
        created_at: '',
      },
      {
        id: 'r-shared',
        sid: 'rshared',
        project_ids: ['p1', 'p2'],
        name: 'shared',
        identity: 'remote', remote_url: 'https://github.com/acme/shared.git',
        created_at: '',
      },
    ];
    const workers: Worker[] = [
      {
        id: 'w1',
        name: 'box1',
        host_group: 'box1',
        status: 'online',
        facts: {
          cpu_cores: 4,
          ram_total_mb: 8192,
          swap_total_mb: 0,
          swap_used_mb: 0,
          disk_total_gb: 100,
          disk_free_gb: 50,
          tmp_is_tmpfs: false,
          is_wsl: false,
          is_container: false,
          is_mac_container: false,
          is_vm: false,
          checkouts: [
            { path: '/work/solo', remote_url: 'https://github.com/acme/solo.git' },
            { path: '/work/shared', remote_url: 'https://github.com/acme/shared.git' },
          ],
        },
      } as Worker,
    ];

    // Solo repo (1 non-default + Ad-hoc) -> deterministic match to p1.
    expect(projectForPath(repos, 'w1', '/work/solo/pkg', workers)).toBe('p1');
    // Shared repo (>1 non-default) -> null (does not guess).
    expect(projectForPath(repos, 'w1', '/work/shared/pkg', workers)).toBeNull();

    // groupWork: cold chat in shared repo lands in Ad-hoc; explicit project_id stays in Beta.
    const groups = groupWork({
      projects,
      repos,
      workers,
      tasks: [
        task('t-shared-cold', 'running', { project_id: '', repo_id: 'r-shared', worker_id: 'w1', workdir: '/work/shared' }),
        task('t-solo', 'running', { project_id: '', repo_id: 'r-solo', worker_id: 'w1', workdir: '/work/solo' }),
      ],
      chats: [
        chat('c-shared-cold', 'working', { worker_id: 'w1', cwd: '/work/shared' }),
        chat('c-shared-beta', 'working', { project_id: 'p2', worker_id: 'w1', cwd: '/work/shared' }),
      ],
      activityOf: () => undefined,
    });
    const byKey = new Map(groups.map((g) => [g.key, g.items.map((i) => i.id)]));
    expect(byKey.get(DEFAULT_PROJECT_ID)).toContain('t-shared-cold');
    expect(byKey.get(DEFAULT_PROJECT_ID)).toContain('c-shared-cold');
    expect(byKey.get('p1')).toContain('t-solo');
    expect(byKey.get('p2')).toContain('c-shared-beta');
  });

  it('FleetStore.removeProject keeps shared repos linked to remaining projects', () => {
    fleet.projects.set([proj(DEFAULT_PROJECT_ID, 'Ad-hoc', { is_default: true }), proj('p1', 'Alpha'), proj('p2', 'Beta')]);
    fleet.repos.set([
      { id: 'r-shared', sid: 'rs', project_ids: ['p1', 'p2'], name: 'shared', identity: 'remote', remote_url: 'https://github.com/acme/shared.git', created_at: '' },
      { id: 'r-only', sid: 'ro', project_ids: ['p1'], name: 'only', identity: 'remote', remote_url: 'https://github.com/acme/only.git', created_at: '' },
    ]);
    fleet.removeProject('p1');
    expect(fleet.repos().map((r) => ({ id: r.id, project_ids: r.project_ids }))).toEqual([
      { id: 'r-shared', project_ids: ['p2'] },
    ]);
  });
});

describe('managed agent chats & deduplication (SYR-6JRD5)', () => {
  it('merges a Task linked to a ChatSession into one chat-backed WorkItem and avoids double-counting slots', () => {
    const linkedTask = task('t-linked', 'running', { worker_id: 'w1', origin: 'orchestrator', prompt: 'Fix flaky test' });
    const managedChat = chat('c-exec-child', 'working', {
      worker_id: 'w1',
      task_id: 't-linked',
      origin: 'orchestrator',
      parent_chat_id: 'c-exec-root',
      fleet_tools: false,
    });
    const workers = { w1: { id: 'w1', name: 'box1', status: 'online' } as Worker };
    const items = buildWorkItems({
      tasks: [linkedTask],
      chats: [managedChat],
      workers,
      projects: [defProj],
      repos: [],
      questions: [],
      holds: [],
      interactive: () => false,
      reviewed: {},
    });
    expect(items).toHaveLength(1);
    expect(items[0].kind).toBe('chat');
    expect(items[0].id).toBe('c-exec-child');
    expect(items[0].control).toBe('ORCH');
    expect(items[0].goal).toBe('Fix flaky test');
    expect(isManagedChatItem(items[0])).toBe(true);
    expect(countWorkerSlots([linkedTask], items).get('w1')).toBe(1);
  });

  it('flips managed chat control from ORCH to YOU when a Take Control hold is active', () => {
    const managedChat = chat('c-exec-child', 'working', {
      worker_id: 'w1',
      origin: 'orchestrator',
      fleet_tools: false,
    });
    const items = buildWorkItems({
      tasks: [],
      chats: [managedChat],
      workers: { w1: { id: 'w1', name: 'box1', status: 'online' } as Worker },
      projects: [defProj],
      repos: [],
      questions: [],
      holds: [
        {
          id: 'h1',
          sid: 'h1',
          scope_kind: 'session',
          chat_id: 'c-exec-child',
          summary: 'The user took control of chat c-1 on box1',
          created_at: '',
        } as any,
      ],
      interactive: () => false,
      reviewed: {},
    });
    expect(items[0].control).toBe('YOU');
  });
});
