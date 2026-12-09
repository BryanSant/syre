import { describe, expect, it } from 'vitest';
import { SessionActivity } from '../models/activity.models';
import { ChatSession, Project, Repo, Task, Worker } from '../models/syre.models';
import { activityFromTaskStatus, bucketOf, chatTitle, groupWork, loadLevelOf, newSessionLabel, normalizeRemoteUrl, nowTitle, projectForPath, taskNow, taskTitle } from './activity-logic';
import { buildWorkItems, countWorkerSlots, isManagedChatItem } from './work-logic';

const proj = (id: string, name: string, extra: Partial<Project> = {}): Project =>
  ({ id, sid: 'p' + id, name, is_default: false, created_at: '', ...extra }) as Project;
const defProj = { id: 'def', sid: 'pdef', name: 'Default Project', is_default: true, created_at: '', autopilot: false, autopilot_paused: false } as Project;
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
        active_tasks: 0,
        last_seen_at: '',
        transport: 'outbound',
        drained: false,
        agents_use_git_bash: false,
        facts: {
          collected_at: '',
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
          collected_at: '',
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
          cause: { actor: 'user', confidence: 'certain' },
          created_at: '',
        },
      ],
      interactive: () => false,
      reviewed: {},
    });
    expect(items[0].control).toBe('YOU');
  });
});
